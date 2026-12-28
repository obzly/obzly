package broker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"obzly/internal/telemetry"

	"github.com/nats-io/nats.go"
)

// Following the zone: with trafficDistribution on the brokers' Service, a new
// connection to it reaches the broker in the client's own zone. That isn't
// enough on its own: a client whose broker restarts reconnects to whichever
// broker answers, and stays there, so after one rolling restart most clients
// sat on one broker and nearly every batch crossed a zone.
//
// So a client tries the Service first when it reconnects, and asks it now and
// then which broker it would get today. When that is never the one it is
// connected to, it moves. A Service that spreads connections evenly (an older
// Kubernetes, a network plugin that ignores trafficDistribution, no broker in
// this zone) returns the current broker too, and the client stays.
const (
	zoneCheckInterval = 5 * time.Minute
	maxZoneInterval   = time.Hour
	// zoneChecks in a row must miss the current broker: brokers that restart
	// one after another shouldn't be followed around.
	zoneChecks = 3
	// evenSpreadOdds: how unlikely an evenly spreading Service must be to miss
	// the current broker in every probe.
	evenSpreadOdds  = 1e-7
	maxZoneBrokers  = 10
	zoneDialTimeout = 2 * time.Second
	maxInfoBytes    = 64 << 10

	// How long a move waits for the calls under way: publishes, reads and acks
	// take milliseconds, a shard's fetch up to idleFetchWait.
	moveRequestWait   = time.Second
	moveFetchWait     = 8 * time.Second
	moveReconnectWait = 5 * time.Second
	moveRetryWait     = 5 * time.Second
	// busy is asked moveAttempts times per move; holding calls back for one that
	// doesn't finish delays the others, so that is given up after maxHolds.
	moveAttempts = 12
	maxHolds     = 2
)

// resultBusy labels a move given up because the connection was never quiet.
const resultBusy = "busy"

var errCallsUnderWay = errors.New("calls under way took too long")

// ConnectOption changes how Connect dials.
type ConnectOption func(*connectSettings)

type connectSettings struct {
	followZone bool
}

// WithZoneFollowing makes reconnects try the Service in url before the brokers'
// own addresses, for FollowZone. It needs a single URL: with a list there is no
// Service to ask.
func WithZoneFollowing(enabled bool) ConnectOption {
	return func(settings *connectSettings) { settings.followZone = enabled }
}

// FollowZone moves the connection back to the broker the Service prefers, until
// ctx ends. busy reports requests that a move would cut off (queries running on
// queriers); it is asked again until there are none. It returns at once for a
// client connected without WithZoneFollowing.
func (c *Client) FollowZone(ctx context.Context, log *slog.Logger, busy func() bool) {
	if c.service == "" {
		return
	}
	follower := &zoneFollower{client: c, log: log, busy: busy, probe: probeBroker, retryWait: moveRetryWait}
	wait := zoneCheckInterval
	for {
		// Jittered, so replicas that started together don't move together.
		timer := time.NewTimer(time.Duration((0.8 + 0.4*rand.Float64()) * float64(wait)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		switch follower.check(ctx) {
		case zoneMoved:
			wait = zoneCheckInterval
		case zoneMissed:
			wait = min(wait*2, maxZoneInterval)
		case zoneStayed:
		}
	}
}

type zoneOutcome int

const (
	zoneStayed zoneOutcome = iota
	zoneMoved
	// zoneMissed: a move that failed or didn't reach a broker the probes found.
	zoneMissed
)

type zoneFollower struct {
	client    *Client
	log       *slog.Logger
	busy      func() bool
	probe     func(ctx context.Context, address string) (string, error)
	retryWait time.Duration

	// checks that missed current in a row, and the brokers they found.
	current string
	missed  int
	found   map[string]bool
}

// check asks the Service for brokers and moves once zoneChecks checks in a row
// never got the current one.
func (z *zoneFollower) check(ctx context.Context) zoneOutcome {
	conn := z.client.Conn
	current := conn.ConnectedServerId()
	brokers := knownBrokers(conn)
	if current == "" || brokers < 2 {
		z.reset(current)
		return zoneStayed
	}
	if current != z.current {
		z.reset(current)
	}
	for range probesPerCheck(brokers) {
		id, err := z.probe(ctx, z.client.service)
		// An unreachable broker: not the time to move.
		if err != nil || id == current {
			z.reset(current)
			return zoneStayed
		}
		z.found[id] = true
	}
	z.missed++
	if z.missed < zoneChecks {
		return zoneStayed
	}
	found := z.found
	z.reset(current)
	return z.move(ctx, found)
}

func (z *zoneFollower) reset(current string) {
	z.current, z.missed, z.found = current, 0, map[string]bool{}
}

// move replaces the connection while nothing is under way on it: a publish cut
// off would be answered 503 and sent again, a fetch's batches would wait for
// AckWait, a query would fail. Only live tail isn't waited for: it can miss the
// lines other replicas publish while the client reconnects (milliseconds).
func (z *zoneFollower) move(ctx context.Context, found map[string]bool) zoneOutcome {
	holds := 0
	for range moveAttempts {
		before := z.client.Conn.ConnectedServerName()
		moved, err := z.client.reconnectQuietly(ctx, z.busy)
		if errors.Is(err, errCallsUnderWay) {
			if holds++; holds == maxHolds {
				return z.giveUp(before)
			}
			err = nil
		}
		switch {
		case err != nil:
			telemetry.BrokerZoneMoves.WithLabelValues(telemetry.ResultError).Inc()
			z.log.Warn("Failed to move the broker connection to this zone", "from", before, "error", err)
			return zoneMissed
		case moved && found[z.client.Conn.ConnectedServerId()]:
			telemetry.BrokerZoneMoves.WithLabelValues(telemetry.ResultOK).Inc()
			z.log.Info("Moved the broker connection to the broker in this zone",
				"from", before, "to", z.client.Conn.ConnectedServerName())
			return zoneMoved
		case moved:
			return zoneMissed
		}
		select {
		case <-ctx.Done():
			return zoneStayed
		case <-time.After(z.retryWait):
		}
	}
	return z.giveUp(z.client.Conn.ConnectedServerName())
}

// giveUp leaves the move to the next checks.
func (z *zoneFollower) giveUp(current string) zoneOutcome {
	telemetry.BrokerZoneMoves.WithLabelValues(resultBusy).Inc()
	z.log.Info("The broker connection is too busy to move to this zone, trying again later", "broker", current)
	return zoneStayed
}

// reconnectQuietly reconnects once every call through the gates has ended,
// holding new ones back meanwhile. moved is false while busy; calls that took
// too long are errCallsUnderWay.
func (c *Client) reconnectQuietly(ctx context.Context, busy func() bool) (moved bool, err error) {
	if busy != nil && busy() {
		return false, nil
	}
	if !c.fetches.shut(moveFetchWait) {
		return false, errCallsUnderWay
	}
	defer c.fetches.open()
	if !c.requests.shut(moveRequestWait) {
		return false, errCallsUnderWay
	}
	defer c.requests.open()
	if busy != nil && busy() {
		return false, nil
	}

	statuses := c.Conn.StatusChanged(nats.CONNECTED)
	defer c.Conn.RemoveStatusListener(statuses)
	if err := c.Conn.ForceReconnect(); err != nil {
		return false, err
	}
	timer := time.NewTimer(moveReconnectWait)
	defer timer.Stop()
	select {
	case <-statuses:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		// The client goes on trying; calls wait for it as in any reconnect.
		return false, errors.New("not connected again yet")
	}
}

// serviceFirst picks the server for each reconnect attempt: the Service, then
// the brokers' own addresses in random order, then a pause and the next round.
type serviceFirst struct {
	service string
	pause   time.Duration

	mu    sync.Mutex
	tried map[string]bool
}

func (s *serviceFirst) next(servers []nats.Server, _ nats.ServerInfo) (*nats.Server, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pick, pause := s.untried(servers), time.Duration(0)
	if pick == nil {
		s.tried = nil
		pick, pause = s.untried(servers), s.pause+time.Duration(rand.Int64N(int64(s.pause/4)+1))
	}
	if pick == nil {
		return nil, 0
	}
	if s.tried == nil {
		s.tried = map[string]bool{}
	}
	s.tried[pick.URL.Host] = true
	return pick, pause
}

func (s *serviceFirst) untried(servers []nats.Server) *nats.Server {
	var candidates []*nats.Server
	for i := range servers {
		if servers[i].URL == nil || s.tried[servers[i].URL.Host] {
			continue
		}
		if servers[i].URL.Host == s.service {
			return &servers[i]
		}
		candidates = append(candidates, &servers[i])
	}
	if len(candidates) == 0 {
		return nil
	}
	return candidates[rand.IntN(len(candidates))]
}

func (s *serviceFirst) connected(*nats.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tried = nil
}

// serviceAddress is the host:port of a single broker URL, "" for a list.
func serviceAddress(rawURL string) string {
	if strings.Contains(rawURL, ",") {
		return ""
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Hostname() == "" {
		return ""
	}
	port := parsed.Port()
	if port == "" {
		port = "4222"
	}
	return net.JoinHostPort(parsed.Hostname(), port)
}

// knownBrokers counts the addresses the cluster told the client about, at
// least one per broker.
func knownBrokers(conn *nats.Conn) int {
	return min(len(conn.DiscoveredServers()), maxZoneBrokers)
}

// probesPerCheck: enough over zoneChecks checks that a Service spreading
// connections evenly over the brokers would almost surely return each.
func probesPerCheck(brokers int) int {
	total := math.Log(evenSpreadOdds) / math.Log(1-1/float64(brokers))
	return int(math.Ceil(total / zoneChecks))
}

// probeBroker returns the id of the broker a new connection to address gets. A
// NATS server introduces itself first, in plain text also with TLS.
func probeBroker(ctx context.Context, address string) (string, error) {
	dialer := net.Dialer{Timeout: zoneDialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(zoneDialTimeout)); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(io.LimitReader(conn, maxInfoBytes)).ReadString('\n')
	if err != nil {
		return "", err
	}
	encoded, ok := strings.CutPrefix(line, "INFO ")
	var info struct {
		ID          string `json:"server_id"`
		TLSRequired bool   `json:"tls_required"`
	}
	if !ok || json.Unmarshal([]byte(encoded), &info) != nil || info.ID == "" {
		return "", fmt.Errorf("no NATS server at %s", address)
	}
	if info.TLSRequired {
		// The broker logs a handshake that ends in EOF as an error, one that
		// starts with something else than TLS as a probe (debug).
		_, _ = conn.Write([]byte("PING\r\n"))
	}
	return info.ID, nil
}

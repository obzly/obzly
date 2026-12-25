// Package rum_usage counts what each web app's visitors sent today, for the
// daily limit and the web apps page. Requests only touch memory; the counts go
// to Valkey, shared by the replicas, once a second.
package rum_usage

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"obzly/internal/cache"
	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

// Usage is one web app's UTC day so far.
type Usage struct {
	EventsToday, RefusedToday int64
	// BytesToday is what the events take up as encoded rows, for the daily limit.
	BytesToday int64
	// LastEventAt is nil when nothing arrived in lastEventTTL.
	LastEventAt *time.Time
}

// Counter counts this replica's events and knows the day's total of all
// replicas as of the last flush.
type Counter struct {
	client  func() valkey.Client
	breaker *cache.Breaker
	log     *slog.Logger
	now     func() time.Time

	mu    sync.Mutex
	days  map[appDay]*dayCount
	flush sync.Mutex
}

type appDay struct {
	app uuid.UUID
	day string
}

type dayCount struct {
	// pending isn't in Valkey yet; sending is on its way there.
	pending, sending counts
	// total is Valkey's count after this replica's last flush.
	total  counts
	lastAt time.Time
}

type counts struct{ events, refused, bytes int64 }

func (c counts) plus(other counts) counts {
	return counts{c.events + other.events, c.refused + other.refused, c.bytes + other.bytes}
}

const (
	flushInterval = time.Second
	callTimeout   = 500 * time.Millisecond
	dayTTL        = 49 * time.Hour
	lastEventTTL  = 90 * 24 * time.Hour

	fieldEvents  = "events"
	fieldRefused = "refused"
	fieldBytes   = "bytes"
)

var counter = NewCounter()

func GetCounter() *Counter { return counter }

func NewCounter() *Counter {
	return &Counter{
		client: cache.GetCache, breaker: cache.GetBreaker(), log: logger.GetLogger(),
		now: func() time.Time { return time.Now().UTC() }, days: map[appDay]*dayCount{},
	}
}

// Read is today's usage of each web app. An app without any, and every app
// while Valkey can't be read, is missing from the map.
func Read(ctx context.Context, appIDs []uuid.UUID) map[uuid.UUID]Usage {
	usage := map[uuid.UUID]Usage{}
	if len(appIDs) == 0 || !cache.GetBreaker().Available() {
		return usage
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	client := cache.GetCache()
	today := dayOf(time.Now().UTC())
	commands := make(valkey.Commands, 0, 2*len(appIDs))
	for _, app := range appIDs {
		commands = append(commands,
			client.B().Hmget().Key(dayKey(appDay{app, today})).Field(fieldEvents, fieldRefused, fieldBytes).Build(),
			client.B().Get().Key(lastEventKey(app)).Build())
	}
	replies := client.DoMulti(ctx, commands...)
	for i, app := range appIDs {
		var entry Usage
		if values, err := replies[2*i].AsStrSlice(); cache.GetBreaker().Observe(err) == nil && len(values) == 3 {
			entry.EventsToday, _ = strconv.ParseInt(values[0], 10, 64)
			entry.RefusedToday, _ = strconv.ParseInt(values[1], 10, 64)
			entry.BytesToday, _ = strconv.ParseInt(values[2], 10, 64)
		}
		if ms, err := replies[2*i+1].AsInt64(); err == nil {
			at := time.UnixMilli(ms).UTC()
			entry.LastEventAt = &at
		}
		if entry != (Usage{}) {
			usage[app] = entry
		}
	}
	return usage
}

// Accepted counts events of app that arrived now.
func (c *Counter) Accepted(app uuid.UUID, events int) {
	c.add(app, counts{events: int64(events)})
}

// AcceptedBytes counts what the accepted events take up, as encoded rows.
func (c *Counter) AcceptedBytes(app uuid.UUID, bytes int) {
	c.add(app, counts{bytes: int64(bytes)})
}

// Refused counts events (or a request, when its events weren't read) that a
// limit or check of app turned away.
func (c *Counter) Refused(app uuid.UUID, events int) {
	c.add(app, counts{refused: int64(events)})
}

// Reached reports whether app has used up today's limit, in events or in the
// bytes that many events may take up. Other replicas' events show up to a second
// late, and while Valkey is down each replica counts its own, so the limit can be
// passed by a little but never stops traffic within it.
func (c *Counter) Reached(app uuid.UUID, limit int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	day := c.days[appDay{app, dayOf(c.now())}]
	if day == nil {
		return false
	}
	used := day.total.plus(day.sending).plus(day.pending)
	return used.events >= limit || used.bytes >= limit*rum_core.DailyBytesPerEvent
}

// Run flushes every second until ctx ends, then once more.
func (c *Counter) Run(ctx context.Context) {
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.Flush()
			return
		case <-ticker.C:
			c.Flush()
		}
	}
}

// Flush adds the pending counts to Valkey. What can't be sent stays pending.
func (c *Counter) Flush() {
	c.flush.Lock()
	defer c.flush.Unlock()
	sending := c.take()
	if len(sending) == 0 {
		return
	}
	totals := make(map[appDay]counts, len(sending))
	err := cache.ErrUnavailable
	if c.breaker.Available() {
		err = c.breaker.Observe(c.send(sending, totals))
	}
	if err != nil {
		c.log.Debug("RUM usage not counted yet, trying again", "error", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range sending {
		day := c.days[key]
		if total, sent := totals[key]; sent {
			day.total = total
		} else {
			day.pending = day.pending.plus(day.sending)
		}
		day.sending = counts{}
	}
}

func (c *Counter) add(app uuid.UUID, n counts) {
	now := c.now()
	key := appDay{app, dayOf(now)}
	c.mu.Lock()
	defer c.mu.Unlock()
	day := c.days[key]
	if day == nil {
		day = &dayCount{}
		c.days[key] = day
	}
	day.pending = day.pending.plus(n)
	if n.events > 0 {
		day.lastAt = now
	}
}

// take moves the pending counts to sending and forgets finished days.
func (c *Counter) take() map[appDay]dayCount {
	today := dayOf(c.now())
	c.mu.Lock()
	defer c.mu.Unlock()
	sending := map[appDay]dayCount{}
	for key, day := range c.days {
		if day.pending == (counts{}) {
			if key.day != today {
				delete(c.days, key)
			}
			continue
		}
		day.sending, day.pending = day.pending, counts{}
		sending[key] = *day
	}
	return sending
}

// send fills totals with the days that reached Valkey.
func (c *Counter) send(sending map[appDay]dayCount, totals map[appDay]counts) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	client := c.client()
	totalAt := make(map[appDay]int, len(sending))
	commands := make(valkey.Commands, 0, 5*len(sending))
	for key, day := range sending {
		totalAt[key] = len(commands)
		hash := dayKey(key)
		commands = append(commands,
			client.B().Hincrby().Key(hash).Field(fieldEvents).Increment(day.sending.events).Build(),
			client.B().Hincrby().Key(hash).Field(fieldBytes).Increment(day.sending.bytes).Build(),
			client.B().Hincrby().Key(hash).Field(fieldRefused).Increment(day.sending.refused).Build(),
			client.B().Expire().Key(hash).Seconds(int64(dayTTL.Seconds())).Build())
		if day.sending.events > 0 {
			commands = append(commands, client.B().Set().Key(lastEventKey(key.app)).
				Value(strconv.FormatInt(day.lastAt.UnixMilli(), 10)).Ex(lastEventTTL).Build())
		}
	}
	replies := client.DoMulti(ctx, commands...)
	var failed error
	for key, i := range totalAt {
		events, err := replies[i].AsInt64()
		if err != nil {
			failed = err
			continue
		}
		// A lost answer here only makes the bytes look too few until the next flush.
		bytes, _ := replies[i+1].AsInt64()
		totals[key] = counts{events: events, bytes: bytes}
	}
	return failed
}

func dayOf(now time.Time) string { return now.Format("20060102") }

func dayKey(key appDay) string { return fmt.Sprintf("rum:usage:%s:%s", key.app, key.day) }

func lastEventKey(app uuid.UUID) string { return "rum:last_event:" + app.String() }

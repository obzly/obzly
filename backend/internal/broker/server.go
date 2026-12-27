// Package broker embeds the NATS JetStream server used as Obzly's durable
// ingest buffer (ARCHITECTURE.md "Scale architecture"). It runs in-process in
// SERVICE_MODE=all (no listener, R1 on local disk) or as a SERVICE_MODE=broker
// StatefulSet of three pods (R3); api and worker replicas connect as clients.
package broker

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"syscall"
	"time"

	"obzly/internal/util/tlsutil"

	"github.com/nats-io/nats-server/v2/server"
)

// routeUser is the fixed username of the broker-to-broker (cluster route)
// credentials; the password is the shared token.
const routeUser = "obzly"

// readyTimeout bounds how long a starting server may take to accept
// connections.
const readyTimeout = 30 * time.Second

// lameDuckDuration: on SIGTERM a broker stops accepting connections and
// moves its clients to the other brokers over this long, inside the pod's
// termination grace period.
const lameDuckDuration = 30 * time.Second

// ServerConfig describes one embedded NATS server.
type ServerConfig struct {
	// Name must be unique in a cluster (the pod name in a StatefulSet).
	Name string
	// StoreDir holds JetStream's file store.
	StoreDir string
	// InProcess: no network listener at all - SERVICE_MODE=all, where the
	// only client is this process.
	InProcess bool
	// Token authenticates clients and, as the route password, peers.
	Token string
	// ClientPort, ClusterPort, MonitorPort: listeners of a broker pod.
	ClientPort, ClusterPort, MonitorPort int
	// ClusterName and Routes (nats-route://host:port, without credentials)
	// join the broker pods; empty Routes means a single broker.
	ClusterName string
	Routes      []string
	// TLS for the client and cluster ports; off while CertFile is empty.
	TLS ServerTLS
	// MemoryLimit: the container's memory limit in bytes (0: none known).
	MemoryLimit int64
}

// jetStreamMaxMemory caps memory-backed streams at a quarter of the
// container (at least 64 MB), 256 MB without a limit. Obzly's streams are
// all file-backed; NATS's default, 75% of the node's RAM, let any memory
// stream take more than the pod has.
func jetStreamMaxMemory(containerBytes int64) int64 {
	const floor, withoutLimit = 64 << 20, 256 << 20
	if containerBytes <= 0 {
		return withoutLimit
	}
	return max(containerBytes/4, floor)
}

// ServerTLS is a broker's certificate (served on both ports and presented to
// peers on routes) and the CA that peers, and clients with VerifyClients,
// must chain to.
type ServerTLS struct {
	CertFile, KeyFile, CAFile string
	VerifyClients             bool
}

// slogAdapter routes the NATS server's log lines into Obzly's logger.
type slogAdapter struct {
	log *slog.Logger
}

// StartServer starts an embedded NATS server with JetStream and waits until
// it accepts connections.
func StartServer(cfg ServerConfig, log *slog.Logger) (*server.Server, error) {
	opts, err := serverOptions(cfg)
	if err != nil {
		return nil, err
	}

	if len(cfg.Routes) > 0 {
		cleared, err := clearReplicatedConsumerStates(cfg.StoreDir)
		if err != nil {
			log.Warn("Could not clear every consumer state file; unacked batches may be dropped after this restart",
				"error", err)
		}
		log.Info("Consumer states will be rebuilt from the broker's Raft logs", "consumers", cleared)
	}

	srv, err := server.NewServer(opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create NATS server: %w", err)
	}
	srv.SetLoggerV2(&slogAdapter{log: log.With("component", "nats")}, false, false, false)
	srv.Start()

	if !srv.ReadyForConnections(readyTimeout) {
		srv.Shutdown()
		return nil, errors.New("NATS server did not become ready")
	}
	return srv, nil
}

func (a *slogAdapter) Noticef(format string, v ...any) { a.log.Info(fmt.Sprintf(format, v...)) }
func (a *slogAdapter) Warnf(format string, v ...any)   { a.log.Warn(fmt.Sprintf(format, v...)) }
func (a *slogAdapter) Fatalf(format string, v ...any)  { a.log.Error(fmt.Sprintf(format, v...)) }
func (a *slogAdapter) Errorf(format string, v ...any)  { a.log.Error(fmt.Sprintf(format, v...)) }
func (a *slogAdapter) Debugf(format string, v ...any)  { a.log.Debug(fmt.Sprintf(format, v...)) }
func (a *slogAdapter) Tracef(format string, v ...any)  { a.log.Debug(fmt.Sprintf(format, v...)) }

func serverOptions(cfg ServerConfig) (*server.Options, error) {
	if cfg.Name == "" {
		return nil, errors.New("broker server name is required")
	}
	if cfg.StoreDir == "" {
		return nil, errors.New("JetStream store directory is required")
	}

	maxStore, err := storeCapacity(cfg.StoreDir)
	if err != nil {
		return nil, err
	}
	opts := &server.Options{
		ServerName:        cfg.Name,
		JetStream:         true,
		StoreDir:          cfg.StoreDir,
		JetStreamMaxStore: maxStore,
		// Bounds memory streams only: no option bounds what replaying a
		// Raft log takes (see checkBrokerRaftLogs in cmd).
		JetStreamMaxMemory: jetStreamMaxMemory(cfg.MemoryLimit),
		MaxPayload:         maxServerPayload,
		// Room for a few shards' fetches at once on one worker's connection
		// before the broker calls it a slow consumer (default 64 MB).
		MaxPending: maxClientPending,
		// Obzly handles SIGTERM itself and shuts the server down in order.
		NoSigs: true,
	}
	if cfg.InProcess {
		opts.DontListen = true
		return opts, nil
	}

	if cfg.Token == "" {
		return nil, errors.New("a broker that listens on the network needs a token")
	}
	opts.Host = "0.0.0.0"
	opts.Port = cfg.ClientPort
	opts.LameDuckDuration = lameDuckDuration
	opts.Authorization = cfg.Token
	opts.HTTPPort = cfg.MonitorPort

	var clusterTLS *tls.Config
	if cfg.TLS.CertFile != "" {
		opts.TLSConfig, clusterTLS, err = serverTLSConfigs(cfg.TLS)
		if err != nil {
			return nil, err
		}
	}

	if len(cfg.Routes) > 0 {
		routes, err := routeURLs(cfg.Routes, cfg.Token)
		if err != nil {
			return nil, err
		}
		opts.Routes = routes
		opts.Cluster = server.ClusterOpts{
			Name:      cfg.ClusterName,
			Host:      "0.0.0.0",
			Port:      cfg.ClusterPort,
			Username:  routeUser,
			Password:  cfg.Token,
			TLSConfig: clusterTLS,
		}
	}
	return opts, nil
}

// serverTLSConfigs builds the client-port and cluster-port configs. Both
// re-read a renewed certificate. On routes each broker is also the other's
// client, so both sides present the certificate and verify the peer, as
// nats-server does for a cluster tls block.
func serverTLSConfigs(cfg ServerTLS) (client, cluster *tls.Config, err error) {
	cert, err := tlsutil.NewReloadingCertificate(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, nil, err
	}
	var pool *x509.CertPool
	if cfg.CAFile != "" {
		if pool, err = tlsutil.LoadCAPool(cfg.CAFile); err != nil {
			return nil, nil, err
		}
	}
	client = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cert.GetCertificate}
	if cfg.VerifyClients {
		client.ClientAuth = tls.RequireAndVerifyClientCert
		client.ClientCAs = pool
	}
	cluster = &tls.Config{
		MinVersion:           tls.VersionTLS12,
		GetCertificate:       cert.GetCertificate,
		GetClientCertificate: cert.GetClientCertificate,
		ClientAuth:           tls.RequireAndVerifyClientCert,
		ClientCAs:            pool,
		RootCAs:              pool,
	}
	return client, cluster, nil
}

// storeCapacity is the size of the volume holding the store. NATS's own
// default is 75% of the space free at startup, so a volume under 4/3 of the
// three streams, or a disk other data had filled, left every api pod waiting
// on "insufficient storage" after a restart.
func storeCapacity(dir string) (int64, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return 0, fmt.Errorf("failed to create the JetStream store directory: %w", err)
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return 0, fmt.Errorf("failed to read the JetStream store volume's size: %w", err)
	}
	return int64(uint64(fs.Blocks) * uint64(fs.Bsize)), nil //nolint:gosec // a volume is far below 8 EiB
}

// routeURLs parses peer route URLs and adds the route credentials.
func routeURLs(routes []string, token string) ([]*url.URL, error) {
	parsed := make([]*url.URL, 0, len(routes))
	for _, route := range routes {
		u, err := url.Parse(route)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("invalid NATS route %q", route)
		}
		u.User = url.UserPassword(routeUser, token)
		parsed = append(parsed, u)
	}
	return parsed, nil
}

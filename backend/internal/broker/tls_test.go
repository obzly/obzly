package broker

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"testing"
	"time"

	tlsutil_testing "obzly/internal/util/tlsutil/testing"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/stretchr/testify/require"
)

// How long a client that must not get in is watched: it retries in the
// background (RetryOnFailedConnect), so Connect itself returns no error.
const refusedClientWatch = 2 * time.Second

func Test_TLSBroker_ClientWithTheCA_ConnectsAndOneWithoutIt_DoesNot(t *testing.T) {
	dir := t.TempDir()
	ca := tlsutil_testing.WriteCA(t, dir, "ca")
	certFile, keyFile := ca.WriteSignedCert(t, dir, "broker", "127.0.0.1", "localhost")
	port := freePorts(t, 1)[0]
	startTestServer(t, ServerConfig{
		Name: "broker-0", StoreDir: t.TempDir(), Token: testToken, ClientPort: port, MonitorPort: -1,
		TLS: ServerTLS{CertFile: certFile, KeyFile: keyFile, CAFile: ca.CertFile},
	})
	url := fmt.Sprintf("nats://127.0.0.1:%d", port)

	trusting, err := ClientTLS(ca.CertFile, "", "")
	require.NoError(t, err)
	client := connectTestClient(t, url, trusting)
	require.Eventually(t, client.Conn.IsConnected, 10*time.Second, 50*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, client.EnsureIngestStreams(ctx, StreamSettings{Replicas: 1, MaxBytes: 1 << 20}))
	state, err := client.Conn.TLSConnectionState()
	require.NoError(t, err)
	require.True(t, state.HandshakeComplete)

	otherCA := tlsutil_testing.WriteCA(t, t.TempDir(), "other-ca")
	untrusting, err := ClientTLS(otherCA.CertFile, "", "")
	require.NoError(t, err)
	refused := map[string]*Client{
		"a client trusting another CA": connectTestClient(t, url, untrusting),
		"a plaintext client":           connectTestClient(t, url, nil),
	}
	for name, client := range refused {
		require.Never(t, client.Conn.IsConnected, refusedClientWatch, 50*time.Millisecond, name)
	}
}

func Test_TLSBroker_VerifyClients_OnlyAClientWithACertificateConnects(t *testing.T) {
	dir := t.TempDir()
	ca := tlsutil_testing.WriteCA(t, dir, "ca")
	certFile, keyFile := ca.WriteSignedCert(t, dir, "broker", "127.0.0.1")
	clientCert, clientKey := ca.WriteSignedCert(t, dir, "api")
	port := freePorts(t, 1)[0]
	startTestServer(t, ServerConfig{
		Name: "broker-0", StoreDir: t.TempDir(), Token: testToken, ClientPort: port, MonitorPort: -1,
		TLS: ServerTLS{CertFile: certFile, KeyFile: keyFile, CAFile: ca.CertFile, VerifyClients: true},
	})
	url := fmt.Sprintf("nats://127.0.0.1:%d", port)

	withCert, err := ClientTLS(ca.CertFile, clientCert, clientKey)
	require.NoError(t, err)
	withoutCert, err := ClientTLS(ca.CertFile, "", "")
	require.NoError(t, err)
	accepted := connectTestClient(t, url, withCert)
	refused := connectTestClient(t, url, withoutCert)

	require.Eventually(t, accepted.Conn.IsConnected, 10*time.Second, 50*time.Millisecond)
	require.Never(t, refused.Conn.IsConnected, refusedClientWatch, 50*time.Millisecond)
}

// Routes over TLS: the three brokers only form an R3 stream if every route
// handshake (each side verifying the other) succeeds.
func Test_TLSBrokerCluster_RoutesOverTLS_ServeAnR3Stream(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a three-node JetStream cluster")
	}
	dir := t.TempDir()
	ca := tlsutil_testing.WriteCA(t, dir, "ca")
	certFile, keyFile := ca.WriteSignedCert(t, dir, "broker", "127.0.0.1")
	ports := freePorts(t, 6)
	clientPorts, clusterPorts := ports[:3], ports[3:]
	var routes, urls []string
	for i := range 3 {
		routes = append(routes, fmt.Sprintf("nats-route://127.0.0.1:%d", clusterPorts[i]))
		urls = append(urls, fmt.Sprintf("nats://127.0.0.1:%d", clientPorts[i]))
	}
	var servers []*server.Server
	for i := range 3 {
		servers = append(servers, startTestServer(t, ServerConfig{
			Name: fmt.Sprintf("broker-%d", i), StoreDir: t.TempDir(), Token: testToken,
			ClientPort: clientPorts[i], ClusterPort: clusterPorts[i], MonitorPort: -1,
			ClusterName: "obzly-test", Routes: routes,
			TLS: ServerTLS{CertFile: certFile, KeyFile: keyFile, CAFile: ca.CertFile},
		}))
	}
	require.Eventually(t, func() bool {
		for _, srv := range servers {
			if srv.NumRoutes() < 2 {
				return false
			}
		}
		return true
	}, 30*time.Second, 100*time.Millisecond, "every broker routes to both peers")

	clientTLS, err := ClientTLS(ca.CertFile, "", "")
	require.NoError(t, err)
	client := connectTestClient(t, strings.Join(urls, ","), clientTLS)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	require.Eventually(t, func() bool {
		attemptCtx, attemptCancel := context.WithTimeout(ctx, 3*time.Second)
		defer attemptCancel()
		return client.EnsureIngestStreams(attemptCtx, StreamSettings{Replicas: 3, MaxBytes: 1 << 20}) == nil
	}, 30*time.Second, 250*time.Millisecond)
	_, err = client.JetStream.Publish(ctx, "ingest.logs.1.project-a", []byte("batch"))
	require.NoError(t, err)
}

func Test_ServerOptions_TLSOff_LeavesBothPortsPlaintext(t *testing.T) {
	opts, err := serverOptions(ServerConfig{
		Name: "broker-0", StoreDir: t.TempDir(), Token: testToken, ClientPort: 4222, ClusterPort: 6222,
		ClusterName: "obzly", Routes: []string{"nats-route://broker-1:6222"},
	})

	require.NoError(t, err)
	require.Nil(t, opts.TLSConfig)
	require.Nil(t, opts.Cluster.TLSConfig)
}

func Test_ServerOptions_TLSOn_RoutesVerifyPeersBothWays(t *testing.T) {
	dir := t.TempDir()
	ca := tlsutil_testing.WriteCA(t, dir, "ca")
	certFile, keyFile := ca.WriteSignedCert(t, dir, "broker", "broker-0.obzly-broker-headless")

	opts, err := serverOptions(ServerConfig{
		Name: "broker-0", StoreDir: t.TempDir(), Token: testToken, ClientPort: 4222, ClusterPort: 6222,
		ClusterName: "obzly", Routes: []string{"nats-route://broker-1:6222"},
		TLS: ServerTLS{CertFile: certFile, KeyFile: keyFile, CAFile: ca.CertFile},
	})

	require.NoError(t, err)
	require.Equal(t, tls.NoClientCert, opts.TLSConfig.ClientAuth, "clients authenticate with the token")
	require.Equal(t, tls.RequireAndVerifyClientCert, opts.Cluster.TLSConfig.ClientAuth)
	require.NotNil(t, opts.Cluster.TLSConfig.RootCAs)
	require.NotNil(t, opts.Cluster.TLSConfig.GetClientCertificate)
}

func Test_ClientTLS_NoFiles_IsPlaintext(t *testing.T) {
	config, err := ClientTLS("", "", "")

	require.NoError(t, err)
	require.Nil(t, config)
}

func connectTestClient(t *testing.T, url string, tlsConfig *tls.Config) *Client {
	t.Helper()
	client, err := Connect(url, testToken, "test", tlsConfig)
	require.NoError(t, err)
	t.Cleanup(func() { client.Conn.Close() })
	return client
}

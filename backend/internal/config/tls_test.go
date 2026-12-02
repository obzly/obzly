package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ValidateTLSSettings_CertWithoutKey_ReturnsError(t *testing.T) {
	cases := map[string]EnvVariables{
		"OTLP_GRPC_TLS_KEY_FILE":      {OtlpGrpcTLSCertFile: "/certs/tls.crt"},
		"OTLP_GRPC_TLS_CERT_FILE":     {OtlpGrpcTLSKeyFile: "/certs/tls.key"},
		"QUERY_RESULTS_TLS_KEY_FILE":  {QueryResultsTLSCertFile: "/certs/tls.crt"},
		"QUERY_RESULTS_TLS_CERT_FILE": {QueryResultsTLSKeyFile: "/certs/tls.key"},
	}
	for missing, env := range cases {
		err := ValidateTLSSettings(env)
		require.Error(t, err, missing)
		assert.Contains(t, err.Error(), missing)
	}
}

func Test_ValidateTLSSettings_PairsSetOrUnset_ReturnsNil(t *testing.T) {
	require.NoError(t, ValidateTLSSettings(EnvVariables{}))
	require.NoError(t, ValidateTLSSettings(EnvVariables{
		OtlpGrpcTLSCertFile: "/certs/tls.crt", OtlpGrpcTLSKeyFile: "/certs/tls.key",
		QueryResultsTLSCertFile: "/certs/tls.crt", QueryResultsTLSKeyFile: "/certs/tls.key",
	}))
	// A coordinator needs only the CA to dial TLS.
	require.NoError(t, ValidateTLSSettings(EnvVariables{QueryResultsTLSCAFile: "/certs/ca.crt"}))
}

func Test_QueryResultsClientTLS_OnWithAnyResultsTLSSetting(t *testing.T) {
	assert.False(t, EnvVariables{}.QueryResultsClientTLS())
	assert.True(t, EnvVariables{QueryResultsTLSCAFile: "/certs/ca.crt"}.QueryResultsClientTLS())
	assert.True(t, EnvVariables{QueryResultsTLSServerName: "obzly-querier.example.svc"}.QueryResultsClientTLS())
	assert.True(t, EnvVariables{
		QueryResultsTLSCertFile: "/certs/tls.crt", QueryResultsTLSKeyFile: "/certs/tls.key",
	}.QueryResultsClientTLS())
}

func Test_ValidateBrokerSettings_NatsTLS(t *testing.T) {
	broker := func(env EnvVariables) EnvVariables {
		env.ServiceMode, env.IngestBuffer, env.NatsToken = ServiceModeBroker, IngestBufferValkey, "t"
		return env
	}
	api := func(env EnvVariables) EnvVariables {
		env.ServiceMode, env.IngestBuffer = ServiceModeAPI, IngestBufferJetStream
		env.NatsURL, env.NatsToken = "nats://broker:4222", "t"
		return env
	}
	routes := "nats-route://broker-0:6222,nats-route://broker-1:6222,nats-route://broker-2:6222"
	cases := []struct {
		name    string
		env     EnvVariables
		wantErr string
	}{
		{"broker without TLS", broker(EnvVariables{NatsRoutes: routes}), ""},
		{"broker cert without key", broker(EnvVariables{NatsTLSCertFile: "/tls/tls.crt"}), "NATS_TLS_KEY_FILE"},
		{"single TLS broker without CA", broker(EnvVariables{
			NatsTLSCertFile: "/tls/tls.crt", NatsTLSKeyFile: "/tls/tls.key",
		}), ""},
		{"TLS broker with routes but no CA", broker(EnvVariables{
			NatsTLSCertFile: "/tls/tls.crt", NatsTLSKeyFile: "/tls/tls.key", NatsRoutes: routes,
		}), "NATS_TLS_CA_FILE"},
		{"TLS broker verifying clients without CA", broker(EnvVariables{
			NatsTLSCertFile: "/tls/tls.crt", NatsTLSKeyFile: "/tls/tls.key", NatsTLSVerifyClients: true,
		}), "NATS_TLS_CA_FILE"},
		{"TLS broker cluster with CA", broker(EnvVariables{
			NatsTLSCertFile: "/tls/tls.crt", NatsTLSKeyFile: "/tls/tls.key", NatsTLSCAFile: "/tls/ca.crt",
			NatsRoutes: routes, NatsTLSVerifyClients: true,
		}), ""},
		{"verifying clients without a certificate", broker(EnvVariables{
			NatsTLSCAFile: "/tls/ca.crt", NatsTLSVerifyClients: true,
		}), "NATS_TLS_CERT_FILE"},
		{"client with only the CA", api(EnvVariables{NatsTLSCAFile: "/tls/ca.crt"}), ""},
		{"client cert without key", api(EnvVariables{
			NatsTLSCAFile: "/tls/ca.crt", NatsTLSClientCertFile: "/tls/client.crt",
		}), "NATS_TLS_CLIENT_KEY_FILE"},
		// A querier doesn't run signal storage, but dials the brokers too.
		{"querier client key without cert", EnvVariables{
			ServiceMode: ServiceModeQuerier, IngestBuffer: IngestBufferValkey,
			NatsTLSClientKeyFile: "/tls/client.key",
		}, "NATS_TLS_CLIENT_CERT_FILE"},
	}
	for _, tc := range cases {
		err := ValidateBrokerSettings(tc.env)
		if tc.wantErr == "" {
			require.NoError(t, err, tc.name)
			continue
		}
		require.Error(t, err, tc.name)
		assert.Contains(t, err.Error(), tc.wantErr, tc.name)
	}
}

func Test_NatsClientTLS_OnWithTheCAOrAClientCertificate(t *testing.T) {
	assert.False(t, EnvVariables{}.NatsClientTLS())
	assert.False(t, EnvVariables{NatsTLSCertFile: "/tls/tls.crt", NatsTLSKeyFile: "/tls/tls.key"}.NatsClientTLS(),
		"a broker's own pair isn't a client setting")
	assert.True(t, EnvVariables{NatsTLSCAFile: "/tls/ca.crt"}.NatsClientTLS())
	assert.True(t, EnvVariables{
		NatsTLSClientCertFile: "/tls/client.crt", NatsTLSClientKeyFile: "/tls/client.key",
	}.NatsClientTLS())
}

func Test_UsesPostgres_EveryModeButTheBroker(t *testing.T) {
	assert.False(t, ServiceModeBroker.UsesPostgres())
	for _, mode := range []ServiceMode{
		"", ServiceModeAll, ServiceModeAPI, ServiceModeWorker, ServiceModeQuerier, ServiceModeControlPlane,
	} {
		assert.True(t, mode.UsesPostgres(), mode)
	}
}

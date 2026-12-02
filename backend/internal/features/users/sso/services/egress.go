package sso_services

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"

	"obzly/internal/util/egress"
)

// ssoHTTPClient reaches identity providers (discovery, JWKS, token): a
// private-network IdP is fine, but never link-local or a cloud metadata
// endpoint. Loopback stays allowed for a local IdP during development, as
// checkAuthorizeURL allows. A proxy from the environment is still used.
var ssoHTTPClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         egress.DialContext(ssoEgressPolicy, &net.Dialer{Timeout: 10 * time.Second}),
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        16,
		IdleConnTimeout:     90 * time.Second,
	},
}

func ssoEgressPolicy(ip net.IP) error {
	if ip.IsLoopback() {
		return nil
	}
	return egress.PrivateNetworkFloor(ip)
}

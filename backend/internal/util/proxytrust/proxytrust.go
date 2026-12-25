// Package proxytrust notices requests forwarded by a proxy that TRUSTED_PROXIES
// doesn't list: their X-Forwarded-For is ignored, so every client behind that
// proxy shares its IP (sign-in limits, IP allow-lists, stored client IPs).
package proxytrust

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"obzly/internal/config"
	"obzly/internal/telemetry"
	"obzly/internal/util/requestlog"

	"github.com/gin-gonic/gin"
)

// warnEvery keeps the log line from repeating on every request.
const warnEvery = time.Hour

// WarnAtStartup flags the likely case of a proxy in front with TRUSTED_PROXIES
// unset: on Kubernetes the API is nearly always behind an ingress or load balancer.
func WarnAtStartup(log *slog.Logger, trustedProxies string) {
	if strings.TrimSpace(trustedProxies) != "" || os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		return
	}
	log.Warn("TRUSTED_PROXIES is unset: behind an ingress or load balancer every client gets its IP, " +
		"so sign-in limits and IP allow-lists treat all clients as one. Set it to the proxy addresses (CIDRs).")
}

// Middleware counts requests with X-Forwarded-For from a peer outside trusted
// (Site health shows them) and logs one warning per warnEvery.
func Middleware(log *slog.Logger, trusted []*net.IPNet) gin.HandlerFunc {
	var lastWarned atomic.Int64
	return func(ctx *gin.Context) {
		if ctx.Request.Header.Get("X-Forwarded-For") != "" && !peerTrusted(ctx.Request.RemoteAddr, trusted) {
			telemetry.UntrustedForwardedFor.Inc()
			now := time.Now().UTC().UnixNano()
			previous := lastWarned.Load()
			if now-previous >= int64(warnEvery) && lastWarned.CompareAndSwap(previous, now) {
				log.Warn("A request came through a proxy not in TRUSTED_PROXIES; its X-Forwarded-For is ignored, "+
					"so clients behind it share its IP. Add the proxy to TRUSTED_PROXIES.",
					"proxy", loggedPeer(ctx.Request))
			}
		}
		ctx.Next()
	}
}

// ParseTrusted is TRUSTED_PROXIES as networks; startup already rejects an
// invalid value, so an error here trusts nobody.
func ParseTrusted() []*net.IPNet {
	networks, err := config.ParseCIDRList(config.GetEnv().TrustedProxies)
	if err != nil {
		return nil
	}
	return networks
}

func peerTrusted(remoteAddr string, trusted []*net.IPNet) bool {
	ip := net.ParseIP(peerHost(remoteAddr))
	if ip == nil {
		return false
	}
	for _, network := range trusted {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// loggedPeer is the peer's address, or only its network on a visitor's path: there the
// "proxy" may be the visitor, and the network is still enough to find a missing one.
func loggedPeer(r *http.Request) string {
	host := peerHost(r.RemoteAddr)
	if !requestlog.IsVisitorPath(r.URL.Path) {
		return host
	}
	address, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	address = address.Unmap().WithZone("")
	bits := 48
	if address.Is4() {
		bits = 24
	}
	network, _ := address.Prefix(bits)
	return network.String()
}

func peerHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

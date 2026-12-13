package browser

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"obzly/internal/synthetics/checks"
	"obzly/internal/util/egress"
)

const (
	// proxyErrorHeader marks the proxy's own answers to plain http requests; stripped from servers'.
	proxyErrorHeader = "X-Obzly-Proxy-Error"
	// maxRunBytes caps what one page load may download.
	maxRunBytes = 256 << 20
)

var errTooMuchData = errors.New("the page downloaded more than 256 MB")

// guardProxy is the only way out of the browser: an HTTP proxy on loopback, alive for one run, that
// resolves and dials every request itself, under the same egress policy as the other checks.
type guardProxy struct {
	policy    egress.Policy
	listener  net.Listener
	server    *http.Server
	transport *http.Transport
	// ctx ends with the proxy and cuts its tunnels.
	ctx    context.Context
	cancel context.CancelFunc
	bytes  atomic.Int64

	mu    sync.Mutex
	hosts map[string]hostOutcome
}

// hostOutcome is how reaching a host (host:port) went: its first connection and its last error.
type hostOutcome struct {
	err          error
	ips          []net.IP
	dns, connect time.Duration
}

func startProxy(policy egress.Policy) (*guardProxy, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	proxy := &guardProxy{
		policy: policy, listener: listener, ctx: ctx, cancel: cancel, hosts: map[string]hostOutcome{},
	}
	proxy.transport = &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return proxy.dial(ctx, address)
		},
		DisableCompression:    true,
		MaxIdleConnsPerHost:   6,
		IdleConnTimeout:       30 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	proxy.server = &http.Server{
		Handler: proxy, ReadHeaderTimeout: 30 * time.Second,
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = proxy.server.Serve(listener) }()
	return proxy, nil
}

func (p *guardProxy) address() string { return p.listener.Addr().String() }

func (p *guardProxy) close() {
	p.cancel()
	_ = p.server.Close()
	p.transport.CloseIdleConnections()
}

// outcome is how connecting to host:port went, if the browser asked for it.
func (p *guardProxy) outcome(hostPort string) (hostOutcome, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	outcome, ok := p.hosts[hostPort]
	return outcome, ok
}

// outcomeOf is outcome for a URL's host.
func (p *guardProxy) outcomeOf(raw string) (hostOutcome, bool) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return hostOutcome{}, false
	}
	return p.outcome(hostPortOf(parsed.Scheme, parsed.Host))
}

// refused reports whether the egress policy refused the host.
func (o hostOutcome) refused() bool { return checks.IsRefused(o.err) }

func (p *guardProxy) overLimit() bool { return p.bytes.Load() > maxRunBytes }

// ServeHTTP tunnels CONNECT (https, wss and ws) and forwards plain http.
func (p *guardProxy) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Method == http.MethodConnect {
		p.tunnel(writer, request)
		return
	}
	if request.URL.Scheme != "http" || request.URL.Host == "" {
		http.Error(writer, "this is a proxy", http.StatusBadRequest)
		return
	}
	p.forward(writer, request)
}

func (p *guardProxy) tunnel(writer http.ResponseWriter, request *http.Request) {
	upstream, err := p.dial(request.Context(), request.Host)
	if err != nil {
		http.Error(writer, err.Error(), statusFor(err))
		return
	}
	defer func() { _ = upstream.Close() }()
	hijacker, ok := writer.(http.Hijacker)
	if !ok {
		http.Error(writer, "can't tunnel", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = client.Close() }()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		return
	}
	// Closing both ends unblocks the copies when the run ends or one side hangs up.
	stop := context.AfterFunc(p.ctx, func() {
		_ = client.Close()
		_ = upstream.Close()
	})
	defer stop()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		_, _ = io.Copy(upstream, buffered)
		closeWrite(upstream)
	}()
	_, _ = io.Copy(client, &countedReader{upstream, p})
	_ = client.Close()
	_ = upstream.Close()
	<-sent
}

func (p *guardProxy) forward(writer http.ResponseWriter, request *http.Request) {
	reverse := &httputil.ReverseProxy{
		Rewrite: func(proxied *httputil.ProxyRequest) {
			proxied.Out.Host = proxied.In.Host
			proxied.Out.Header.Del("Proxy-Connection")
		},
		Transport:     p.transport,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		ModifyResponse: func(response *http.Response) error {
			response.Header.Del(proxyErrorHeader)
			response.Body = struct {
				io.Reader
				io.Closer
			}{&countedReader{response.Body, p}, response.Body}
			return nil
		},
		ErrorHandler: func(writer http.ResponseWriter, _ *http.Request, err error) {
			writer.Header().Set(proxyErrorHeader, "1")
			p.recordError(hostPortOf(request.URL.Scheme, request.URL.Host), err)
			http.Error(writer, "", statusFor(err))
		},
	}
	reverse.ServeHTTP(writer, request)
}

// dial connects to address under the egress policy and remembers how it went.
func (p *guardProxy) dial(ctx context.Context, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if p.overLimit() {
		return nil, errTooMuchData
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(p.ctx, cancel)()
	dialed, err := checks.Dial(ctx, p.policy, host, port)
	if err != nil {
		p.recordError(net.JoinHostPort(strings.ToLower(host), port), err)
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if key := net.JoinHostPort(strings.ToLower(host), port); p.hosts[key].ips == nil {
		p.hosts[key] = hostOutcome{ips: dialed.IPs, dns: dialed.DNS, connect: dialed.Connect}
	}
	return dialed.Conn, nil
}

func (p *guardProxy) recordError(hostPort string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	outcome := p.hosts[hostPort]
	outcome.err = err
	p.hosts[hostPort] = outcome
}

// countedReader counts what a page downloads and stops it past maxRunBytes.
type countedReader struct {
	io.Reader
	proxy *guardProxy
}

func (r *countedReader) Read(buffer []byte) (int, error) {
	n, err := r.Reader.Read(buffer)
	if r.proxy.bytes.Add(int64(n)) > maxRunBytes {
		return n, errTooMuchData
	}
	return n, err
}

func statusFor(err error) int {
	if checks.IsRefused(err) {
		return http.StatusForbidden
	}
	return http.StatusBadGateway
}

func closeWrite(conn net.Conn) {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
	}
}

// hostPortOf is a URL's host:port, lower case, with the scheme's default port filled in.
func hostPortOf(scheme, host string) string {
	if name, port, err := net.SplitHostPort(host); err == nil {
		return net.JoinHostPort(strings.ToLower(name), port)
	}
	port := "80"
	if scheme == "https" || scheme == "wss" {
		port = "443"
	}
	return net.JoinHostPort(strings.ToLower(strings.Trim(host, "[]")), port)
}

package browser

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
)

// leakPage is served by the self-test's proxy under a loopback address: a secure context, so
// WebTransport is tried as well.
const leakPage = "http://127.0.0.1/"

// leakScript asks for %[1]s (TCP) and %[2]s (UDP) in every way a page can, and gives them a moment.
const leakScript = `(async () => {
	const tries = [
		() => fetch("http://%[1]s/fetch", {mode: "no-cors"}),
		() => { new WebSocket("ws://%[1]s/ws") },
		() => {
			const peer = new RTCPeerConnection({iceServers: [{urls: "stun:%[2]s"}]});
			peer.createDataChannel("x");
			return peer.createOffer().then((offer) => peer.setLocalDescription(offer));
		},
		() => { new WebTransport("https://%[2]s/").ready.catch(() => {}) },
	];
	for (const attempt of tries) { try { Promise.resolve(attempt()).catch(() => {}) } catch {} }
	await new Promise((resolve) => setTimeout(resolve, 1500));
	return location.href;
})()`

// leakTest listens where nothing a page sends may arrive, and serves leakPage as its proxy.
type leakTest struct {
	tcp, proxy net.Listener
	udp        net.PacketConn
	server     *http.Server
	arrived    atomic.Int64
}

func newLeakTest() (*leakTest, error) {
	test := &leakTest{}
	var err error
	if test.tcp, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		return nil, err
	}
	if test.udp, err = net.ListenPacket("udp", "127.0.0.1:0"); err != nil {
		test.close()
		return nil, err
	}
	if test.proxy, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		test.close()
		return nil, err
	}
	test.server = &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.String() != leakPage {
				http.Error(writer, "refused", http.StatusForbidden)
				return
			}
			writer.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(writer, "<title>obzly-probe self-test</title>")
		})}
	go func() { _ = test.server.Serve(test.proxy) }()
	go func() {
		for {
			connection, err := test.tcp.Accept()
			if err != nil {
				return
			}
			test.arrived.Add(1)
			_ = connection.Close()
		}
	}()
	go func() {
		buffer := make([]byte, 1500)
		for {
			if _, _, err := test.udp.ReadFrom(buffer); err != nil {
				return
			}
			test.arrived.Add(1)
		}
	}()
	return test, nil
}

func (l *leakTest) close() {
	if l.server != nil {
		_ = l.server.Close()
	}
	for _, closer := range []io.Closer{l.tcp, l.udp, l.proxy} {
		if closer != nil {
			_ = closer.Close()
		}
	}
}

// run loads the page in s, whose proxy is l's, and fails when anything went around it.
func (l *leakTest) run(ctx context.Context) error {
	navigated, err := call(ctx, page.Navigate, page.NavigateParams{URL: leakPage})
	if err != nil {
		return err
	}
	if navigated.ErrorText != "" {
		return fmt.Errorf("%w: a page didn't go through it (%s)", ErrOptions, navigated.ErrorText)
	}
	yes := true
	answer, err := call(ctx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:   fmt.Sprintf(leakScript, l.tcp.Addr(), l.udp.LocalAddr()),
		AwaitPromise: &yes, ReturnByValue: &yes,
	})
	if err != nil {
		return err
	}
	if answer.Result == nil || string(answer.Result.Value) != `"`+leakPage+`"` {
		return fmt.Errorf("the browser started but can't run a page")
	}
	if l.arrived.Load() > 0 {
		return fmt.Errorf("%w: a test page reached the network around it", ErrOptions)
	}
	return nil
}

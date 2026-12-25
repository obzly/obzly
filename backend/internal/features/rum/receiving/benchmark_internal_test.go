package rum_receiving

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	rum_core "obzly/internal/features/rum/core"

	"github.com/google/uuid"
)

// The accept path in one replica: checks, decoding, masking, encoding and
// batching; events are thrown away instead of queued.
func Benchmark_Receive(b *testing.B) {
	const start = `"at":1699999998500,"vid":"0123456789abcdef","path":"/products/1842"`
	page := []string{
		`{"t":"view",` + start + `,"nav":"load","load":1234}`,
		`{"t":"vitals",` + start + `,"lcp":2100,"inp":80,"cls":0.05,"fcp":900,"ttfb":120,"lcpTtfb":120,"lcpDelay":300,` +
			`"lcpLoad":900,"lcpRender":780,"lcpEl":"main > img.hero"}`,
		`{"t":"request",` + start + `,"m":"GET","url":"/api/v1/products/1842?x=1","st":200,"dur":88,` +
			`"tid":"4bf92f3577b34da6a3ce929d0e0e4736"}`,
		`{"t":"request",` + start + `,"m":"POST","url":"https://api.example.com/v1/cart/9","st":500,"dur":412}`,
		`{"t":"leave",` + start + `}`,
	}
	failure := `{"t":"error",` + start + `,"kind":"error","name":"TypeError","msg":"No order 12345678 for alex@example.com",` +
		`"stack":"TypeError: No order` + strings.Repeat(`\n    at pay (https://shop.example.com/assets/app-3f2a9c1d.js?v=1:10:1234567)`, 40) + `"}`
	full := make([]string, 0, rum_core.MaxEvents)
	for len(full) < rum_core.MaxEvents {
		full = append(full, page...)
	}
	open := func(app *rum_core.App) { app.RateLimitsEnabled = false }

	for _, run := range []struct {
		name   string
		app    func(*rum_core.App)
		send   sent
		status int
	}{
		{"page of 5 events", open, sent{body: request(page...)}, http.StatusNoContent},
		{"refused, over the event rate", func(app *rum_core.App) { app.DailyLimit = rum_core.MaxDailyLimit }, sent{body: request(page...)}, 0},
		{"50 events", open, sent{body: request(full...)}, http.StatusNoContent},
		{"error with a 3 KB stack", open, sent{body: request(failure)}, http.StatusNoContent},
		{"refused, unknown key", open, sent{body: request(page...), key: "obz_rum_x"}, http.StatusUnauthorized},
		{"refused, wrong site", open, sent{body: request(page...), origin: "https://evil.example"}, http.StatusBadRequest},
		{"hostile: 64 KB of brackets", open, sent{body: strings.Repeat(`{"a":`, 13_000)}, http.StatusBadRequest},
		{"hostile: 64 KB of digits in a message", open, sent{body: request(`{"t":"error",` + start + `,"msg":"` +
			strings.Repeat("1 ", 31_000) + `"}`)}, http.StatusNoContent},
		{"hostile: 64 KB of stack lines", open, sent{body: request(`{"t":"error",` + start + `,"stack":"` +
			strings.Repeat(`@http://a:1\n`, 5_000) + `"}`)}, http.StatusNoContent},
	} {
		b.Run(run.name, func(b *testing.B) {
			f := newFixture(b, run.app)
			f.service.batcher.Stop()
			f.service.batcher = newBatcher(func(uuid.UUID, []rowID, [][]byte) error { return nil }, 1<<30, discard())
			f.service.batcher.start()
			defer f.service.batcher.Stop()
			b.SetBytes(int64(len(run.send.body)))
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					recorder := httptest.NewRecorder()
					f.router.ServeHTTP(recorder, f.request(run.send))
					// Given back, or this would measure the Site's ceiling of events.
					f.service.limits.site.Debit(
						struct{}{}, -rum_core.MaxEvents, rum_core.SiteEventsPerSecond, rum_core.SiteEventsBurst)
					f.service.limits.siteApps.Debit(
						f.app.ID, -rum_core.MaxEvents, rum_core.SiteAppEventsPerSecond, rum_core.SiteAppEventsBurst)
					if run.status != 0 && recorder.Code != run.status {
						b.Errorf("status %d", recorder.Code)
						return
					}
				}
			})
		})
	}
}

// With limits on, every accepted request also asks Valkey for its share of
// the event rate. A new web app and address each time, so none is refused.
func Benchmark_Receive_WithinTheLimits(b *testing.B) {
	f := newFixture(b, nil)
	body := request(validEvent)
	b.ReportAllocs()
	for i := range b.N {
		f.app.ID = uuid.New()
		address := fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255)
		if response := f.send(sent{body: body, ip: address}); response.Code != http.StatusNoContent {
			b.Fatalf("status %d", response.Code)
		}
	}
}

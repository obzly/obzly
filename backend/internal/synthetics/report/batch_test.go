package report

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/spec"
)

type batchCall struct {
	id    string
	seq   int
	total int
}

// batchSite answers each cost chunk with the next of answers.
func batchSite(t *testing.T, answers ...func(w http.ResponseWriter)) (*Sender, spec.Destination, *[]batchCall,
	*[]time.Duration,
) {
	t.Helper()
	calls, waits := &[]batchCall{}, &[]time.Duration{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := gzip.NewReader(r.Body)
		require.NoError(t, err)
		var batch spec.CostBatch
		require.NoError(t, json.NewDecoder(body).Decode(&batch))
		*calls = append(*calls, batchCall{batch.BatchID, batch.Seq, batch.Total})
		if len(*calls) > len(answers) {
			t.Errorf("unexpected call %d", len(*calls))
			return
		}
		answers[len(*calls)-1](w)
	}))
	t.Cleanup(server.Close)
	sender := &Sender{Client: NewClient(30 * time.Second), sleep: func(ctx context.Context, wait time.Duration) error {
		*waits = append(*waits, wait)
		return ctx.Err()
	}}
	return sender, spec.Destination{OTLPURL: server.URL, APIKey: "obz_test"}, calls, waits
}

func answer(status int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func Test_SendCost_AChunkThatGotLost_IsSentAgain_InTheSameBatch(t *testing.T) {
	dropped := func(w http.ResponseWriter) { panic(http.ErrAbortHandler) }
	busy := func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "60")
		answer(http.StatusTooManyRequests, `{"error":"full"}`)(w)
	}
	sender, destination, calls, waits := batchSite(t, answer(200, `{"applied":false}`), dropped, busy,
		answer(200, `{"applied":true}`))

	err := sender.SendCost(context.Background(), destination,
		spec.CostBatch{Rows: make([]spec.CostRow, MaxCostRowsPerChunk+1)})

	require.NoError(t, err)
	require.Len(t, *calls, 4)
	for i, seq := range []int{1, 2, 2, 2} {
		require.Equal(t, batchCall{(*calls)[0].id, seq, 2}, (*calls)[i])
	}
	require.Equal(t, []time.Duration{5 * time.Second, time.Minute}, *waits)
}

func Test_SendCost_WhileTheSiteStoresTheBatch_WaitsForIt(t *testing.T) {
	sender, destination, calls, waits := batchSite(t, answer(200, `{"applied":false,"applying":true}`),
		answer(200, `{"applied":false,"applying":true}`), answer(200, `{"applied":true}`))

	require.NoError(t, sender.SendCost(context.Background(), destination, spec.CostBatch{}))
	require.Len(t, *calls, 3)
	require.Equal(t, []time.Duration{10 * time.Second, 20 * time.Second}, *waits)
}

func Test_SendCost_RefusedOrNotStored_ReturnsAnError(t *testing.T) {
	sender, destination, calls, _ := batchSite(t, answer(400, `{"error":"bad day"}`))
	require.ErrorContains(t, sender.SendCost(context.Background(), destination, spec.CostBatch{}), "bad day")
	require.Len(t, *calls, 1, "the same request would be refused again")

	sender, destination, _, _ = batchSite(t, answer(200, `{"applied":false}`))
	require.Error(t, sender.SendCost(context.Background(), destination, spec.CostBatch{}))
}

func Test_CostProgress_OfASiteThatKeepsNone_IsNotSupported(t *testing.T) {
	for name, reply := range map[string]func(w http.ResponseWriter){
		"v1.3.10":       answer(404, `{"error":"not found"}`),
		"a proxy's 405": answer(405, "<html>"),
		"a web page":    answer(200, "<html>"),
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reply(w) }))
		sender, destination := &Sender{Client: NewClient(time.Second)}, spec.Destination{OTLPURL: server.URL}
		_, err := sender.CostProgress(context.Background(), destination, "conn-1")
		require.ErrorIs(t, err, ErrNotSupported, name)
		err = sender.SaveCostProgress(context.Background(), destination, spec.CostProgress{ConnectionID: "conn-1"})
		require.ErrorIs(t, err, ErrNotSupported, name)
		server.Close()
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answer(503, `{"error":"down"}`)(w)
	}))
	defer server.Close()
	_, err := (&Sender{Client: NewClient(time.Second)}).CostProgress(context.Background(),
		spec.Destination{OTLPURL: server.URL}, "conn-1")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotSupported, "a Site that is down may well keep progress")
}

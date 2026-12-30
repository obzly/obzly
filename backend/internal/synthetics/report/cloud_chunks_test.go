package report

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/spec"
)

func Test_CloudBatches_InChunks_SendAccountsAndReadScopesOnce(t *testing.T) {
	var chunks []map[string]any
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			body, _ = gzip.NewReader(r.Body)
		}
		var chunk map[string]any
		_ = json.NewDecoder(body).Decode(&chunk)
		chunks = append(chunks, chunk)
		_ = json.NewEncoder(w).Encode(map[string]bool{"applied": chunk["seq"] == chunk["total"]})
	}))
	defer site.Close()
	sender := &Sender{Client: site.Client()}
	destination := spec.Destination{OTLPURL: site.URL}
	accounts := []spec.CloudAccount{{ID: "111122223333"}}

	require.NoError(t, sender.SendAdvice(context.Background(), destination, spec.AdviceBatch{Scoped: true,
		Accounts: accounts, Read: []spec.AdviceRead{{Section: spec.AdviceChecks, Account: "111122223333"}},
		Retried:         []spec.AdviceSection{{Section: spec.AdviceChecks, State: spec.AdviceOK}},
		Recommendations: make([]spec.CostRecommendation, MaxAdviceRecommendationsPerChunk+1)}))
	require.NoError(t, sender.SendPosture(context.Background(), destination, spec.PostureBatch{Accounts: accounts,
		Findings: make([]spec.PostureFinding, MaxPostureFindingsPerChunk+1)}))

	require.Len(t, chunks, 4)
	for _, key := range []string{"accounts", "read", "retried"} {
		require.NotEmpty(t, chunks[0][key], key)
		require.Empty(t, chunks[1][key], key)
	}
	require.Equal(t, true, chunks[1]["scoped"])
	require.NotEmpty(t, chunks[2]["accounts"])
	require.Empty(t, chunks[3]["accounts"])
}

func Test_SendPosture_SendsWhatTheBaselineLookedAtAgainApart_AndLosesNothing(t *testing.T) {
	var got spec.PostureBatch
	chunks := 0
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			body, _ = gzip.NewReader(r.Body)
		}
		var chunk spec.PostureBatch
		_ = json.NewDecoder(body).Decode(&chunk)
		chunks++
		require.LessOrEqual(t, len(chunk.Findings)+len(chunk.Recheck.Findings), MaxPostureFindingsPerChunk)
		for _, finding := range chunk.Findings {
			require.Equal(t, spec.PostureSourceNative, finding.Source)
		}
		chunk = chunk.FromWire()
		got.Runs, got.Findings = append(got.Runs, chunk.Runs...), append(got.Findings, chunk.Findings...)
		_ = json.NewEncoder(w).Encode(map[string]bool{"applied": chunk.Seq == chunk.Total})
	}))
	defer site.Close()
	native := spec.PostureRun{Account: "1", Region: "eu-west-1", Source: spec.PostureSourceNative}
	recheck := spec.PostureRun{Account: "1", Region: "eu-west-1", Source: spec.PostureSourceBaseline, KnownOnly: true}
	batch := spec.PostureBatch{Runs: []spec.PostureRun{recheck, native}}
	for i := range 2*MaxPostureFindingsPerChunk + 10 {
		run := batch.Runs[i%2]
		batch.Findings = append(batch.Findings, spec.PostureFinding{Account: run.Account, Region: run.Region,
			Source: run.Source, Control: strconv.Itoa(i)})
	}

	sender := &Sender{Client: site.Client()}
	require.NoError(t, sender.SendPosture(context.Background(), spec.Destination{OTLPURL: site.URL}, batch))

	require.Equal(t, 3, chunks)
	require.ElementsMatch(t, batch.Runs, got.Runs)
	require.ElementsMatch(t, batch.Findings, got.Findings)
}

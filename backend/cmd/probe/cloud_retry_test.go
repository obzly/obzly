package main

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

	"obzly/internal/cloud/discovery"
	"obzly/internal/synthetics/spec"
)

func Test_AdviceRetryDue_OnlyWithSomethingUnread_AndNotTooOften(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	require.False(t, adviceRetryDue(nil, now))
	require.True(t, adviceRetryDue(&discovery.AdviceRetry{}, now), "at the next cost refresh")
	require.False(t, adviceRetryDue(&discovery.AdviceRetry{After: now.Add(time.Hour)}, now))
}

func Test_CostState_KeepsTheAdviceRetryOverARestart(t *testing.T) {
	p := testProbe(t)
	connection := spec.CloudConnection{ID: "conn-1", Provider: spec.ProviderAWS}
	retry := &discovery.AdviceRetry{Sections: []string{spec.AdviceChecks}, Accounts: []string{"111122223333"}}
	p.saveCostState(connection, costFileState{Scope: costScope(connection),
		State: discovery.CostState{AdviceRetry: retry}})
	require.Equal(t, retry, p.loadCostState(connection).State.AdviceRetry)
}

func Test_RetryAdvice_SendsTheRetriedSections_AndWaitsADayWhenTheyStillFail(t *testing.T) {
	bodies := make(chan map[string]any, 4)
	site := siteOf(t, "/v1/cloud/advice", bodies)
	p := testProbe(t)
	state := discovery.CostState{AdviceRetry: &discovery.AdviceRetry{Sections: []string{spec.AdviceChecks}}}
	scan := spec.CloudScan{Cost: &spec.CostScanInfo{}}

	// No provider: every section fails, without a cloud call.
	p.retryAdvice(context.Background(), spec.CloudConnection{ID: "conn-1", Provider: "none"},
		spec.Destination{ID: "d", OTLPURL: site.URL}, &state, &scan)

	batch := <-bodies
	require.Nil(t, batch["sections"], "only the retried sections change on the Site")
	require.Len(t, batch["retried"], 1)
	require.Equal(t, []string{spec.AdviceChecks}, state.AdviceRetry.Sections)
	require.False(t, adviceRetryDue(state.AdviceRetry, time.Now()))
	require.True(t, adviceRetryDue(state.AdviceRetry, time.Now().Add(adviceRetryEvery)))
	require.Nil(t, scan.Cost.Advice, "the last full refresh's report stays")
}

func Test_Apply_RetiredPosture_IsToldToItsSite_UntilTheConfigDropsIt(t *testing.T) {
	bodies := make(chan map[string]any, 4)
	site := siteOf(t, "/v1/cloud/posture", bodies)
	p := testProbe(t)
	config := testConfig()
	config.Destinations[0].OTLPURL = site.URL
	config.RetiredPosture = []spec.RetiredPosture{
		{ConnectionID: "conn-1", ConnectionName: "Contoso", Provider: spec.ProviderAWS, DestinationID: "d"},
		{ConnectionID: "conn-2", Provider: spec.ProviderAWS, DestinationID: "unknown"},
	}

	p.apply(t.Context(), config, "1")

	select {
	case batch := <-bodies:
		require.Equal(t, "conn-1", batch["connectionId"])
		require.Equal(t, true, batch["retired"])
	case <-time.After(5 * time.Second):
		t.Fatal("the Site wasn't told")
	}
	p.apply(t.Context(), config, "2")
	p.apply(t.Context(), testConfig(), "3")
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Empty(t, p.checks)
	require.Empty(t, bodies, "an unchanged config doesn't send again")
}

// The Site closes a connection's findings when it stops reading posture into a project.
func Test_PostureState_AfterAMoveOrTurningPostureOff_LetsTheNextRefreshStartSoon(t *testing.T) {
	p := testProbe(t)
	connection := spec.CloudConnection{ID: "conn-1", Provider: spec.ProviderAWS, DestinationID: "d"}
	saved := postureFileState{LastRunAt: time.Now().UTC(), DestinationID: "d"}
	p.savePostureState(connection, saved)
	require.Equal(t, saved.LastRunAt, p.loadPostureState(connection).LastRunAt, "a restart doesn't read early")

	moved := connection
	moved.DestinationID = "other"
	require.Zero(t, p.loadPostureState(moved))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p.cloudLoop(ctx, connection, spec.Destination{ID: "d"}, spec.ProbeInfo{})
	require.Zero(t, p.loadPostureState(connection))
}

func siteOf(t *testing.T, path string, bodies chan<- map[string]any) *httptest.Server {
	t.Helper()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			body, _ = gzip.NewReader(r.Body)
		}
		var batch map[string]any
		_ = json.NewDecoder(body).Decode(&batch)
		bodies <- batch
		_, _ = w.Write([]byte(`{"applied":true}`))
	}))
	t.Cleanup(site.Close)
	return site
}

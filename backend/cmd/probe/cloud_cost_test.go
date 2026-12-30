package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"obzly/internal/cloud/discovery"
	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
)

// costWorld is AWS, the control plane and a Site in one server.
type costWorld struct {
	url string

	mu sync.Mutex
	// keepsProgress: the Site is v1.3.11 or later.
	keepsProgress bool
	// siteStatus, when set, is the Site's answer to everything, chunkStatus to chunks.
	siteStatus, chunkStatus int
	progress                map[string]json.RawMessage
	retired                 []string
	batches                 []spec.CostBatch
	scans                   []spec.CloudScan
	// adviceReads are the paid calls for recommendations, freeReads the others.
	costReads, adviceReads, freeReads int
	// onFreeAdvice, when set, runs at a free call for recommendations.
	onFreeAdvice func()
}

func newCostWorld(t *testing.T) *costWorld {
	t.Helper()
	world := &costWorld{keepsProgress: true, progress: map[string]json.RawMessage{}}
	server := httptest.NewServer(world)
	t.Cleanup(server.Close)
	world.url = server.URL
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	for name, value := range map[string]string{
		"AWS_CONFIG_FILE": empty, "AWS_SHARED_CREDENTIALS_FILE": empty, "AWS_PROFILE": "", "AWS_SESSION_TOKEN": "",
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_ACCESS_KEY_ID": "AKIDTESTONLY", "AWS_MAX_ATTEMPTS": "1",
		"AWS_SECRET_ACCESS_KEY": strings.Repeat("x", 20), "AWS_ENDPOINT_URL": server.URL,
	} {
		t.Setenv(name, value)
	}
	return world
}

func (c *costWorld) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	reply := func(status int, body string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/v1/synthetics/probe/cloud/"):
		var scan spec.CloudScan
		_ = json.NewDecoder(r.Body).Decode(&scan)
		c.scans = append(c.scans, scan)
		reply(http.StatusOK, "{}")
	case strings.HasPrefix(r.URL.Path, "/v1/cloud/"):
		c.site(r, reply)
	case strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".GetCostAndUsage"):
		c.costReads++
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		day := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02")
		reply(http.StatusOK, fmt.Sprintf(`{"ResultsByTime":[{"TimePeriod":{"Start":"%s","End":"%s"},"Estimated":true,
			"Groups":[{"Keys":["Amazon EC2","us-east-1"],"Metrics":{"UnblendedCost":{"Amount":"1","Unit":"USD"},
			"AmortizedCost":{"Amount":"1","Unit":"USD"}}}]}]}`, day, day))
	case strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".GetCostForecast"):
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		reply(http.StatusOK, `{"Total":{"Amount":"5","Unit":"USD"},"ForecastResultsByTime":[]}`)
	default:
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "Action=GetCallerIdentity") {
			w.Header().Set("Content-Type", "text/xml")
			reply(http.StatusOK, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
				<GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:user/obzly</Arn><UserId>AIDA</UserId>
				<Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`)
			return
		}
		if !strings.HasPrefix(r.Header.Get("X-Amz-Target"), "AWSInsightsIndexService.") {
			c.freeReads++
			if c.adviceReads > 0 && c.onFreeAdvice != nil {
				c.onFreeAdvice()
			}
		} else {
			c.adviceReads++
		}
		reply(http.StatusBadRequest, `{"__type":"AccessDeniedException","message":"no"}`)
	}
}

func (c *costWorld) site(r *http.Request, reply func(status int, body string)) {
	switch {
	case c.siteStatus != 0:
		reply(c.siteStatus, `{"error":"not now"}`)
	case r.Method == http.MethodPost && c.chunkStatus != 0:
		reply(c.chunkStatus, `{"error":"refused"}`)
	case r.Method == http.MethodPost:
		body, _ := gzip.NewReader(r.Body)
		var batch spec.CostBatch
		if r.URL.Path == report.CostPath && json.NewDecoder(body).Decode(&batch) == nil {
			c.batches = append(c.batches, batch)
		}
		reply(http.StatusOK, `{"applied":true}`)
	case !c.keepsProgress:
		reply(http.StatusNotFound, `{"error":"not found"}`)
	case r.Method == http.MethodGet:
		id := r.URL.Query().Get("connection")
		answer, _ := json.Marshal(spec.CostProgress{ConnectionID: id, State: c.progress[id]})
		reply(http.StatusOK, string(answer))
	default:
		var saved spec.CostProgress
		_ = json.NewDecoder(r.Body).Decode(&saved)
		if saved.Retired {
			c.retired = append(c.retired, saved.ConnectionID)
		} else {
			c.progress[saved.ConnectionID] = saved.State
		}
		reply(http.StatusOK, `{"saved":true}`)
	}
}

func (c *costWorld) probe(t *testing.T) *probe {
	p := testProbe(t)
	p.api = &controlPlane{base: c.url, token: "obzp_test", http: http.DefaultClient}
	return p
}

func (c *costWorld) destination() spec.Destination {
	return spec.Destination{ID: "d", OTLPURL: c.url, APIKey: "obz_test"}
}

func costConnection() spec.CloudConnection {
	return spec.CloudConnection{
		ID: "7d1f0a52-0000-4000-8000-000000000001", Name: "Contoso-Prod", Provider: spec.ProviderAWS, Scope: "account",
		ScopeID: "123456789012", Access: spec.AccessProbe, DestinationID: "d", Uses: []string{spec.UseCost},
		Cost: &spec.CostSettings{Source: spec.CostSourceAPI, Scope: spec.CostScopeAccount, RefreshHours: 12},
	}
}

func Test_RefreshCost_AnotherMemberOrARestart_GoesOnFromTheSitesProgress(t *testing.T) {
	world, connection, now := newCostWorld(t), costConnection(), time.Now().UTC()

	wait, ok := world.probe(t).refreshCost(context.Background(), connection, world.destination(), now)
	require.True(t, ok)
	require.Equal(t, 12*time.Hour, wait)
	require.Equal(t, 1, world.costReads)
	require.Positive(t, world.adviceReads)
	advice, free := world.adviceReads, world.freeReads

	other := world.probe(t)
	wait, ok = other.refreshCost(context.Background(), connection, world.destination(), now.Add(time.Hour))
	require.True(t, ok)
	require.InDelta(t, 11*time.Hour, wait, float64(time.Minute))
	require.Equal(t, 1, world.costReads, "an empty disk doesn't make it pay again")

	wait, ok = other.refreshCost(context.Background(), connection, world.destination(), now.Add(13*time.Hour))
	require.True(t, ok)
	require.Equal(t, 12*time.Hour, wait)
	require.Equal(t, 2, world.costReads)
	require.Equal(t, advice, world.adviceReads, "no paid call for recommendations is repeated")
	require.Greater(t, world.freeReads, free, "what was denied is tried again")
	require.Greater(t, world.batches[1].From, world.batches[0].From, "the 90 days aren't read again")
}

func Test_RefreshCost_WhenTheSiteRefusesTheBatch_TriesAgainSoon_AndKeepsWhatArrived(t *testing.T) {
	world, connection, now := newCostWorld(t), costConnection(), time.Now().UTC()
	world.chunkStatus = http.StatusBadRequest
	p := world.probe(t)

	_, ok := p.refreshCost(context.Background(), connection, world.destination(), now)
	require.False(t, ok)
	require.Zero(t, world.adviceReads, "nothing more is paid for while the Site takes nothing")
	require.Equal(t, spec.UseError, world.scans[0].Uses[spec.UseCost].State)

	world.chunkStatus = 0
	wait, ok := p.refreshCost(context.Background(), connection, world.destination(), now.Add(costRetryAfter))
	require.True(t, ok, "it is due again at once")
	require.Equal(t, 12*time.Hour, wait)
	require.Len(t, world.batches, 1)
}

func Test_RetryAdvice_WhenTheSiteRefusesIt_PaysAgainOnlyAfterADay(t *testing.T) {
	world, connection := newCostWorld(t), costConnection()
	world.chunkStatus = http.StatusBadRequest
	// What a failed sign-in leaves: everything, before a paid call was made.
	state := discovery.CostState{AdviceAt: time.Now(), AdviceRetry: &discovery.AdviceRetry{Sections: []string{
		spec.AdviceRightsizing, spec.AdviceChecks, spec.AdviceCommitments, spec.AdvicePlanner}}}
	p, scan := world.probe(t), spec.CloudScan{Cost: &spec.CostScanInfo{}}

	require.True(t, p.refreshAdvice(context.Background(), connection, world.destination(), &state, &scan))
	paid := world.adviceReads
	require.Positive(t, paid)
	p.refreshAdvice(context.Background(), connection, world.destination(), &state, &scan)

	require.Equal(t, paid, world.adviceReads)
	require.Len(t, state.AdviceRetry.Sections, 4, "nothing of it arrived")
	require.True(t, adviceRetryDue(state.AdviceRetry, time.Now().Add(adviceRetryEvery)))
}

func Test_RefreshCost_CutOffWhileReadingFreeAdvice_KeepsThePaidPart(t *testing.T) {
	world, connection, now := newCostWorld(t), costConnection(), time.Now().UTC()
	ctx, stop := context.WithCancel(context.Background())
	world.onFreeAdvice = stop
	p := world.probe(t)

	_, _ = p.refreshCost(ctx, connection, world.destination(), now)

	require.Error(t, ctx.Err())
	require.Zero(t, p.running.Load())
	paid := world.adviceReads
	require.Positive(t, paid)
	var saved costFileState
	require.NoError(t, json.Unmarshal(world.progress[connection.ID], &saved))
	require.Equal(t, []string{spec.AdviceRightsizing, spec.AdviceChecks}, saved.State.AdviceRetry.Sections)

	world.onFreeAdvice = nil
	free := world.freeReads
	_, ok := world.probe(t).refreshCost(context.Background(), connection, world.destination(), now.Add(13*time.Hour))
	require.True(t, ok)
	require.Equal(t, paid, world.adviceReads, "nothing is paid for twice")
	require.Greater(t, world.freeReads, free, "the rest is read again")
}

func Test_RefreshCost_WhenTheSiteIsUnreachable_ReadsNothingPaid(t *testing.T) {
	world := newCostWorld(t)
	world.siteStatus = http.StatusServiceUnavailable

	_, ok := world.probe(t).refreshCost(context.Background(), costConnection(), world.destination(), time.Now().UTC())

	require.False(t, ok)
	require.Zero(t, world.costReads)
	require.Contains(t, world.scans[0].Uses[spec.UseCost].Message, "couldn't read progress from the Site")
}

func Test_RefreshCost_WithASiteBeforeV1311_KeepsProgressOnItsDisk(t *testing.T) {
	world, connection, now := newCostWorld(t), costConnection(), time.Now().UTC()
	world.keepsProgress = false
	first := world.probe(t)
	_, ok := first.refreshCost(context.Background(), connection, world.destination(), now)
	require.True(t, ok)

	restarted := world.probe(t)
	restarted.cachePath = first.cachePath
	_, ok = restarted.refreshCost(context.Background(), connection, world.destination(), now.Add(time.Hour))
	require.True(t, ok)
	require.Equal(t, 1, world.costReads)

	// The Site is upgraded: it knows nothing yet, the disk does.
	world.keepsProgress = true
	_, ok = restarted.refreshCost(context.Background(), connection, world.destination(), now.Add(2*time.Hour))
	require.True(t, ok)
	require.Equal(t, 1, world.costReads)
	_, _ = restarted.refreshCost(context.Background(), connection, world.destination(), now.Add(13*time.Hour))
	require.NotEmpty(t, world.progress[connection.ID])
}

func Test_RetryIn_DoublesUpToTheInterval(t *testing.T) {
	require.Equal(t, 15*time.Minute, retryIn(0, 12*time.Hour))
	require.Equal(t, time.Hour, retryIn(2, 12*time.Hour))
	require.Equal(t, 12*time.Hour, retryIn(99, 12*time.Hour))
}

func Test_Apply_TellsTheSiteWhichConnectionsStoppedReadingCost(t *testing.T) {
	world := newCostWorld(t)
	p := world.probe(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p.apply(ctx, &spec.ProbeConfig{Destinations: []spec.Destination{world.destination()},
		RetiredCost: []spec.RetiredCost{{ConnectionID: "gone", DestinationID: "d"}, {ConnectionID: "x", DestinationID: "?"}},
	}, "etag")

	require.Eventually(t, func() bool {
		world.mu.Lock()
		defer world.mu.Unlock()
		return len(world.retired) == 1 && world.retired[0] == "gone"
	}, 5*time.Second, 10*time.Millisecond)
	p.apply(ctx, &spec.ProbeConfig{}, "etag-2")
	require.Empty(t, p.checks)
}

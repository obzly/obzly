package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
)

// postureSite answers when a connection was last read (nothing when lastRead is empty) and refuses or
// takes batches.
type postureSite struct {
	*httptest.Server
	lastRead string
	refuse   string
	batches  int
}

func newPostureSite(t *testing.T) *postureSite {
	site := &postureSite{}
	site.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != report.PosturePath:
			_, _ = io.WriteString(w, "{}")
		case r.Method == http.MethodGet && site.lastRead == "":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, site.lastRead)
		default:
			site.batches++
			if site.refuse != "" {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = io.WriteString(w, site.refuse)
				return
			}
			_, _ = io.WriteString(w, `{"applied":true}`)
		}
	}))
	t.Cleanup(site.Close)
	return site
}

func Test_RefreshPosture_AMemberThatTakesOver_WaitsForTheRestOfTheInterval(t *testing.T) {
	site, p, now := newPostureSite(t), testProbe(t), time.Now().UTC()
	p.api = &controlPlane{base: site.URL, token: "obzp_test", http: site.Client()}
	destination := spec.Destination{ID: "d", OTLPURL: site.URL}
	connection := spec.CloudConnection{ID: "conn-1", Provider: "none", DestinationID: "d",
		Posture: &spec.PostureSettings{RefreshHours: 12}}

	site.lastRead = `{"connectionId":"conn-1","scannedAt":"` + now.Add(-5*time.Hour).Format(time.RFC3339Nano) + `"}`
	wait, ok := p.refreshPosture(context.Background(), connection, destination, now)
	require.True(t, ok)
	require.InDelta(t, 7*time.Hour, wait, float64(time.Second))
	require.Zero(t, p.loadPostureState(connection), "it read nothing")

	site.lastRead = `{"connectionId":"conn-1"}`
	wait, ok = p.refreshPosture(context.Background(), connection, destination, now)
	require.True(t, ok)
	require.Equal(t, 12*time.Hour, wait)
	require.False(t, p.loadPostureState(connection).LastRunAt.IsZero(), "it read the connection")

	// A Site before v1.3.11 can't tell: the member goes by its own.
	site.lastRead = ""
	wait, ok = p.refreshPosture(context.Background(), connection, destination, now.Add(time.Hour))
	require.True(t, ok)
	require.InDelta(t, 11*time.Hour, wait, float64(time.Minute))
}

func Test_RunPosture_TooManyFindingsForTheSite_SaysSo_AndWaitsForTheInterval(t *testing.T) {
	world := newCostWorld(t)
	site, p := newPostureSite(t), world.probe(t)
	site.refuse = `{"code":"` + report.BatchTooLargeCode + `","error":"the batch is larger than this Site stores at once"}`
	destination := spec.Destination{ID: "d", OTLPURL: site.URL}
	connection := costConnection()
	connection.Cost, connection.Uses, connection.Regions = nil, []string{spec.UsePosture}, []string{"eu-west-1"}

	require.True(t, p.runPosture(context.Background(), connection, destination), "not tried again soon")

	require.Equal(t, 1, site.batches, "nor sent again")
	use := world.scans[0].Uses[spec.UsePosture]
	require.Equal(t, spec.UseError, use.State)
	require.Contains(t, use.Message, "too many findings to store")
	require.Contains(t, use.Message, "fewer regions")
	require.False(t, p.loadPostureState(connection).LastRunAt.IsZero(), "a restart doesn't read early")

	narrowed := connection
	narrowed.Regions = []string{"eu-west-1", "us-east-1"}
	require.Zero(t, p.loadPostureState(narrowed), "once it covers something else, it is read soon")
}

func Test_SendRetiredPosture_APanic_DoesNotStopTheProbe(t *testing.T) {
	p := testProbe(t)
	p.sender = nil

	require.NotPanics(t, func() {
		p.sendRetiredPosture(context.Background(), spec.RetiredPosture{}, spec.Destination{})
	})
}

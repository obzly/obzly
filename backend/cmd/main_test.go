package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/stretchr/testify/assert"
)

// index.html and runtime-config.js change on every deploy, so they must never
// be cached like hashed assets.
func Test_CacheControlFor(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"/index.html", "no-cache"},
		{"/runtime-config.js", "no-cache"},
		{"/assets/index-DfYHiBiQ.css", "public, max-age=31536000, immutable"},
		{"/assets/index-BkF7G9SR.js", "public, max-age=31536000, immutable"},
		{"/favicon.ico", "public, max-age=3600"},
		{"/logo.png", "public, max-age=3600"},
		{"/icons/foo.svg", "public, max-age=3600"},
	}

	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			assert.Equal(t, tc.want, cacheControlFor(tc.path))
		})
	}
}

// A control plane answered OTLP exports (POST /v1/traces) with index.html
// and 200, so OBI pointed at it dropped all data while reporting success.
func Test_FrontendFallback_NonPageRequests_ReturnJSON404(t *testing.T) {
	staticDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html></html>"), 0o600))

	cases := []struct {
		name           string
		method, path   string
		isControlPlane bool
		wantStatus     int
		wantBody       string
	}{
		{
			"OTLP export on control plane",
			http.MethodPost,
			"/v1/traces",
			true,
			http.StatusNotFound,
			"send telemetry to a Site",
		},
		{
			"OTLP GET on control plane",
			http.MethodGet,
			"/v1/metrics",
			true,
			http.StatusNotFound,
			"send telemetry to a Site",
		},
		{"unknown POST", http.MethodPost, "/some/page", false, http.StatusNotFound, "not found"},
		{"unknown API path", http.MethodGet, "/api/v1/nope", false, http.StatusNotFound, "not found"},
		{"SPA route", http.MethodGet, "/dashboards", false, http.StatusOK, "<html>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.NoRoute(frontendFallback(staticDir, tc.isControlPlane))

			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(tc.method, tc.path, nil))

			assert.Equal(t, tc.wantStatus, recorder.Code)
			assert.Contains(t, recorder.Body.String(), tc.wantBody)
		})
	}
}

func Test_FrontendFallback_PathOutsideStaticDir_ServesIndexInstead(t *testing.T) {
	root := t.TempDir()
	staticDir := filepath.Join(root, "ui", "build")
	require.NoError(t, os.MkdirAll(staticDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html></html>"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "secret.txt"), []byte("not for clients"), 0o600))

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.NoRoute(frontendFallback(staticDir, false))

	for _, path := range []string{"/../../secret.txt", "/assets/../../../secret.txt", "/..%2f..%2fsecret.txt"} {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))

		assert.Equal(t, http.StatusOK, recorder.Code, path)
		assert.Contains(t, recorder.Body.String(), "<html>", path)
		assert.NotContains(t, recorder.Body.String(), "not for clients", path)
	}
}

func Test_OpenQueryExecutorDB_CapsMemoryAndSpillsUnderTheGivenDir(t *testing.T) {
	spillDir := filepath.Join(t.TempDir(), "query-results", "spill")

	db, err := openQueryExecutorDB("819MB", spillDir, "2GB")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	var limit, tempDir, maxTemp string
	require.NoError(t, db.QueryRow(
		"SELECT current_setting('memory_limit'), current_setting('temp_directory'), current_setting('max_temp_directory_size')",
	).Scan(&limit, &tempDir, &maxTemp))
	require.Equal(t, "781.0 MiB", limit)
	require.Equal(t, spillDir, filepath.Dir(tempDir), "a directory of its own under the spill root")
	require.Equal(t, "1.8 GiB", maxTemp)
	require.DirExists(t, spillDir)
}

func Test_OpenQueryExecutorDB_RemovesSpillFilesLeftByAKilledExecutor(t *testing.T) {
	spillDir := filepath.Join(t.TempDir(), "query-results", "spill")
	require.NoError(t, os.MkdirAll(spillDir, 0o755))
	leftover := filepath.Join(spillDir, "duckdb_temp_storage_S32K-0.tmp")
	require.NoError(t, os.WriteFile(leftover, []byte("spilled"), 0o644))

	db, err := openQueryExecutorDB("819MB", spillDir, "2GB")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	require.NoFileExists(t, leftover)
	require.DirExists(t, spillDir)
}

// A broker caps Go's heap below its container, or a restart's stream
// recovery is OOM-killed; GOMEMLIMIT, or no container limit, leaves it be.
func Test_BrokerGoMemoryLimit_IsNinetyPercentOfTheContainerUnlessGOMEMLIMITIsSet(t *testing.T) {
	assert.Equal(t, int64(1932735283), brokerGoMemoryLimit(2<<30, false))
	assert.Zero(t, brokerGoMemoryLimit(2<<30, true))
	assert.Zero(t, brokerGoMemoryLimit(0, false))
}

// A broker whose stream Raft log may not fit its memory says so before the
// replay, with a limit that fits: in the homelab a 2 GB log crash-looped a
// 2 GiB broker with nothing in its log but the start of the replay.
func Test_CheckBrokerRaftLogs_LogNearTheMemoryLimit_WarnsWithARecommendedLimit(t *testing.T) {
	store := t.TempDir()
	block := filepath.Join(store, "jetstream", "$SYS", "_js_", "S-R3F-logs", "msgs", "1.blk")
	require.NoError(t, os.MkdirAll(filepath.Dir(block), 0o755))
	require.NoError(t, os.WriteFile(block, make([]byte, 1<<20), 0o600))
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))

	checkBrokerRaftLogs(log, store, 2<<20)

	assert.Contains(t, out.String(), "level=WARN")
	assert.Contains(t, out.String(), "group=S-R3F-logs")
	assert.Contains(t, out.String(), "recommendedLimit=")

	out.Reset()
	checkBrokerRaftLogs(log, store, 64<<20)
	assert.Contains(t, out.String(), "level=INFO")
	assert.NotContains(t, out.String(), "recommendedLimit=")
}

// A querier's Go limit leaves room for its DuckDB executor's use, unless
// GOMEMLIMIT is set or the pod has no memory limit.
func Test_ReplicaGoMemoryLimit_FollowsDuckDBUnlessGOMEMLIMITIsSet(t *testing.T) {
	assert.Equal(t, int64(4<<30)*9/10-(1<<30), replicaGoMemoryLimit(4<<30, 1<<30, false))
	assert.Equal(t, int64(1<<30), replicaGoMemoryLimit(4<<30, 4<<30, false), "never under a quarter")
	assert.Zero(t, replicaGoMemoryLimit(4<<30, 1<<30, true))
	assert.Zero(t, replicaGoMemoryLimit(0, 1<<30, false))
}

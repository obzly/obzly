package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"obzly/internal/config"
	"obzly/internal/storage/segments"

	ginzip "github.com/gin-contrib/gzip"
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
			router.NoRoute(frontendFallback(staticDir, "", tc.isControlPlane))

			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(tc.method, tc.path, nil))

			assert.Equal(t, tc.wantStatus, recorder.Code)
			assert.Contains(t, recorder.Body.String(), tc.wantBody)
		})
	}
}

// After an upgrade, a tab still on the old index.html requests lazy chunks the
// new build doesn't have; answering them with index.html (200) hid the cause.
func Test_FrontendFallback_MissingAsset_Returns404AndAssetsCacheForever(t *testing.T) {
	staticDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(staticDir, "assets"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html></html>"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(staticDir, "assets", "QueryComponent-AbC123.js"), []byte("export{}"), 0o600))

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.NoRoute(frontendFallback(staticDir, "", false))

	cases := []struct {
		path       string
		wantStatus int
		wantCache  string
		wantBody   string
	}{
		{"/assets/QueryComponent-AbC123.js", http.StatusOK, "public, max-age=31536000, immutable", "export{}"},
		{"/assets/QueryComponent-Old999.js", http.StatusNotFound, "no-cache", "not found"},
		{"/", http.StatusOK, "no-cache", "<html>"},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tc.path, nil))

			assert.Equal(t, tc.wantStatus, recorder.Code)
			assert.Equal(t, tc.wantCache, recorder.Header().Get("Cache-Control"))
			assert.Contains(t, recorder.Body.String(), tc.wantBody)
		})
	}
}

// A read-only root filesystem can't hold the generated runtime-config.js,
// so RUNTIME_CONFIG_FILE points at a writable volume; the build's copy stays.
func Test_FrontendFallback_RuntimeConfigFileSet_ServesItForRuntimeConfigJS(t *testing.T) {
	staticDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html></html>"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(staticDir, "runtime-config.js"), []byte("build copy"), 0o600))
	generated := filepath.Join(t.TempDir(), "runtime-config.js")
	require.NoError(t, os.WriteFile(generated, []byte("window.__RUNTIME_CONFIG__ = {};"), 0o600))
	serve := func(runtimeConfigFile string) *httptest.ResponseRecorder {
		gin.SetMode(gin.TestMode)
		router := gin.New()
		router.NoRoute(frontendFallback(staticDir, runtimeConfigFile, false))
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/runtime-config.js", nil))
		return recorder
	}

	set := serve(generated)
	assert.Equal(t, http.StatusOK, set.Code)
	assert.Equal(t, "window.__RUNTIME_CONFIG__ = {};", set.Body.String())
	assert.Equal(t, "no-cache", set.Header().Get("Cache-Control"))
	assert.Equal(t, "build copy", serve("").Body.String())
}

func Test_FrontendFallback_PathOutsideStaticDir_ServesIndexInstead(t *testing.T) {
	root := t.TempDir()
	staticDir := filepath.Join(root, "ui", "build")
	require.NoError(t, os.MkdirAll(staticDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html></html>"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "secret.txt"), []byte("not for clients"), 0o600))

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.NoRoute(frontendFallback(staticDir, "", false))

	for _, path := range []string{"/../../secret.txt", "/assets/../../../secret.txt", "/..%2f..%2fsecret.txt"} {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))

		assert.Equal(t, http.StatusOK, recorder.Code, path)
		assert.Contains(t, recorder.Body.String(), "<html>", path)
		assert.NotContains(t, recorder.Body.String(), "not for clients", path)
	}
}

func Test_OpenQueryExecutorDB_CapsMemoryAndThreadsAndSpillsUnderTheGivenDir(t *testing.T) {
	segments.SetMaxSpillSize("2GB")
	t.Cleanup(func() { segments.SetMaxSpillSize(segments.DefaultMaxSpillSize) })
	spillDir := filepath.Join(t.TempDir(), "query-results", "spill")

	handle, err := openQueryExecutorDB("819MB", spillDir, 2)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Close() })

	var limit, tempDir, maxTemp string
	var threads int
	require.NoError(t, handle.DB.QueryRow(
		"SELECT current_setting('memory_limit'), current_setting('temp_directory'), "+
			"current_setting('max_temp_directory_size'), current_setting('threads')",
	).Scan(&limit, &tempDir, &maxTemp, &threads))
	require.Equal(t, "781.0 MiB", limit)
	require.Equal(t, 2, threads, "the pod's CPU limit, not every core of the node")
	require.Equal(t, spillDir, filepath.Dir(tempDir), "a directory of its own under the spill root")
	require.Equal(t, "1.8 GiB", maxTemp)
	require.DirExists(t, spillDir)
}

func Test_OpenQueryExecutorDB_RemovesSpillFilesLeftByAKilledExecutor(t *testing.T) {
	spillDir := filepath.Join(t.TempDir(), "query-results", "spill")
	require.NoError(t, os.MkdirAll(spillDir, 0o755))
	leftover := filepath.Join(spillDir, "duckdb_temp_storage_S32K-0.tmp")
	require.NoError(t, os.WriteFile(leftover, []byte("spilled"), 0o644))

	handle, err := openQueryExecutorDB("819MB", spillDir, 2)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Close() })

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

func Test_IngestBufferBudget_DefaultsToAnEighthOfTheContainer(t *testing.T) {
	assert.Equal(t, int64(3<<30/8), ingestBufferBudget(0, 3<<30))
	assert.Equal(t, int64(512<<20), ingestBufferBudget(512<<20, 3<<30), "as set")
	assert.Zero(t, ingestBufferBudget(-1, 3<<30), "none")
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

// A 3 GiB worker reading a deep backlog was OOM-killed when merges started
// beside a Go heap grown to twice the held batches.
func Test_WorkerGoMemoryLimit_LeavesRoomForMergesAndTheHeldBatches(t *testing.T) {
	for _, gib := range []int64{1, 2, 3, 4, 8, 16} {
		container := gib << 30
		buffered := ingestBufferBudget(0, container)
		merge := segments.MemoryLimitBytes(segments.ContainerShare(container, 1.0/5, 200_000_000, 1_000_000_000))

		limit := workerGoMemoryLimit(container, 0, buffered)

		assert.Less(t, limit+merge*4/3, container*8/10, "%d GiB: a merge fits beside Go", gib)
		assert.GreaterOrEqual(t, limit, 3*buffered, "%d GiB: decoded batches take twice their bytes", gib)
	}
	const gib = int64(1 << 30)
	assert.Equal(t, 4*gib*9/10-3*gib/2-gib, workerGoMemoryLimit(4*gib, 5*gib/2, gib/2), "DuckDB busy")
	assert.Equal(t, gib, workerGoMemoryLimit(4*gib, 4*gib, gib/2), "never under a quarter")
	assert.Equal(t, 3*gib, workerGoMemoryLimit(4*gib, 0, gib), "a larger INGEST_BUFFER_MAX_BYTES keeps its room")
}

// UI files were gzipped again on every request; the build's .br and .gz
// copies are sent as they are, never compressed twice.
func Test_FrontendFallback_PrecompressedCopies_AreSentForTheAcceptedEncoding(t *testing.T) {
	staticDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(staticDir, "assets"), 0o750))
	files := map[string]string{
		"index.html": "<html>raw</html>", "index.html.gz": "gz-index", "index.html.br": "br-index",
		"assets/app-AbC123.js": "export{raw}", "assets/app-AbC123.js.gz": "gz-app", "assets/app-AbC123.js.br": "br-app",
		"assets/plain-AbC123.css": strings.Repeat("a{color:red}", 300),
		"runtime-config.js":       "window.__RUNTIME_CONFIG__ = {};", "runtime-config.js.gz": "stale copy",
	}
	built := time.Now().Add(-time.Minute)
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(staticDir, name), []byte(content), 0o600))
		// As the build script leaves them: each copy has its file's time.
		require.NoError(t, os.Chtimes(filepath.Join(staticDir, name), built, built))
	}
	router := frontendRouter(staticDir)

	cases := []struct {
		path, accept        string
		wantBody, encoding  string
		wantType, wantCache string
	}{
		{"/assets/app-AbC123.js", "gzip, deflate, br", "br-app", "br", "text/javascript", "immutable"},
		{"/assets/app-AbC123.js", "gzip", "gz-app", "gzip", "text/javascript", "immutable"},
		{"/assets/app-AbC123.js", "br;q=0, gzip;q=0.8", "gz-app", "gzip", "text/javascript", "immutable"},
		{"/assets/app-AbC123.js", "", "export{raw}", "", "text/javascript", "immutable"},
		{"/assets/app-AbC123.js", "identity", "export{raw}", "", "text/javascript", "immutable"},
		{"/dashboards", "br", "br-index", "br", "text/html", "no-cache"},
		{"/", "gzip", "gz-index", "gzip", "text/html", "no-cache"},
		{"/runtime-config.js", "deflate", "window.__RUNTIME_CONFIG__ = {};", "", "text/javascript", "no-cache"},
	}
	for _, tc := range cases {
		t.Run(tc.path+" "+tc.accept, func(t *testing.T) {
			recorder := frontendRequest(router, http.MethodGet, tc.path, tc.accept)

			assert.Equal(t, http.StatusOK, recorder.Code)
			assert.Equal(t, tc.wantBody, recorder.Body.String())
			assert.Equal(t, tc.encoding, recorder.Header().Get("Content-Encoding"))
			assert.Contains(t, recorder.Header().Get("Content-Type"), tc.wantType)
			assert.Contains(t, recorder.Header().Get("Cache-Control"), tc.wantCache)
			assert.Equal(t, "Accept-Encoding", recorder.Header().Get("Vary"))
		})
	}

	// Without a copy, or for runtime-config.js, the middleware still gzips.
	for _, path := range []string{"/assets/plain-AbC123.css", "/runtime-config.js"} {
		recorder := frontendRequest(router, http.MethodGet, path, "gzip")
		assert.Equal(t, "gzip", recorder.Header().Get("Content-Encoding"), path)
		reader, err := gzip.NewReader(recorder.Body)
		require.NoError(t, err, path)
		body, err := io.ReadAll(reader)
		require.NoError(t, err, path)
		assert.Equal(t, files[strings.TrimPrefix(path, "/")], string(body), path)
	}

	api := frontendRequest(router, http.MethodGet, "/api/v1/ping", "gzip")
	assert.Equal(t, "gzip", api.Header().Get("Content-Encoding"), "API responses are still gzipped")

	missing := frontendRequest(router, http.MethodGet, "/assets/gone-Old999.js", "br, gzip")
	assert.Equal(t, http.StatusNotFound, missing.Code)
	assert.Equal(t, "no-cache", missing.Header().Get("Cache-Control"))

	head := frontendRequest(router, http.MethodHead, "/assets/app-AbC123.js", "br")
	assert.Equal(t, http.StatusOK, head.Code)
	assert.Equal(t, "br", head.Header().Get("Content-Encoding"))
	assert.Empty(t, head.Body.String())
}

// Other people's sites load the RUM script: always the same address, readable
// from any origin, no cookie, and never index.html when it's missing.
func Test_FrontendFallback_RUMScript_IsServedToOtherSites(t *testing.T) {
	staticDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(staticDir, "rum", "v1"), 0o750))
	// In order: a compressed copy older than its file is ignored.
	for _, file := range [][2]string{
		{"index.html", "<html></html>"}, {"logo.png", "png"},
		{"rum/v1/obzly-rum.js", "(function(){})()"}, {"rum/v1/obzly-rum.js.br", "br-rum"},
	} {
		require.NoError(t, os.WriteFile(filepath.Join(staticDir, file[0]), []byte(file[1]), 0o600))
	}
	router := frontendRouter(staticDir)

	script := frontendRequest(router, http.MethodGet, "/rum/v1/obzly-rum.js", "br")
	assert.Equal(t, http.StatusOK, script.Code)
	assert.Equal(t, "br-rum", script.Body.String())
	assert.Contains(t, script.Header().Get("Content-Type"), "text/javascript")
	assert.Equal(t, "*", script.Header().Get("Access-Control-Allow-Origin"))
	assert.Empty(t, script.Header().Get("Access-Control-Allow-Credentials"))
	assert.Equal(t, rumScriptCache, script.Header().Get("Cache-Control"))
	assert.Empty(t, script.Header().Values("Set-Cookie"))

	for _, path := range []string{"/rum/v1/obzly-rum-old.js", "/rum/v1/", "/rum/v1/runtime-config.js"} {
		missing := frontendRequest(router, http.MethodGet, path, "")
		assert.Equal(t, http.StatusNotFound, missing.Code, path)
		assert.NotContains(t, missing.Body.String(), "<html>", path)
		assert.Equal(t, "no-cache", missing.Header().Get("Cache-Control"), path)
	}

	// Nothing else is opened to other sites, and the UI's own pages still load.
	for _, path := range []string{"/", "/rum", "/rum/pages", "/logo.png"} {
		other := frontendRequest(router, http.MethodGet, path, "")
		assert.Equal(t, http.StatusOK, other.Code, path)
		assert.Empty(t, other.Header().Get("Access-Control-Allow-Origin"), path)
	}
}

// A build copied over without its copies must not be answered with the old
// build's compressed files.
func Test_FrontendFallback_CopyOlderThanItsFile_IsIgnored(t *testing.T) {
	staticDir := t.TempDir()
	app := filepath.Join(staticDir, "app.js")
	require.NoError(t, os.WriteFile(app+".br", []byte("old build"), 0o600))
	require.NoError(t, os.WriteFile(app, []byte("new build"), 0o600))
	past := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(app+".br", past, past))

	recorder := frontendRequest(frontendRouter(staticDir), http.MethodGet, "/app.js", "br")

	assert.Equal(t, "new build", recorder.Body.String())
	assert.Empty(t, recorder.Header().Get("Content-Encoding"))
}

func Test_AcceptsEncoding(t *testing.T) {
	cases := []struct {
		header, coding string
		want           bool
	}{
		{"gzip, deflate, br", "br", true},
		{"gzip, deflate", "br", false},
		{"br;q=0", "br", false},
		{"BR ; q=0.5", "br", true},
		{"*", "br", true},
		{"*;q=0, gzip", "br", false},
		{"br;q=0, *", "br", false},
		{"", "gzip", false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, acceptsEncoding(tc.header, tc.coding), "%q %s", tc.header, tc.coding)
	}
}

// frontendRouter is the UI as main mounts it: the gzip middleware, then the fallback.
func frontendRouter(staticDir string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ginzip.Gzip(ginzip.DefaultCompression, ginzip.WithCustomShouldCompressFn(gzipResponse(staticDir, ""))))
	router.GET("/api/v1/ping", func(c *gin.Context) { c.String(http.StatusOK, strings.Repeat("pong", 1000)) })
	router.NoRoute(frontendFallback(staticDir, "", false))
	return router
}

func frontendRequest(router http.Handler, method, path, acceptEncoding string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	if acceptEncoding != "" {
		request.Header.Set("Accept-Encoding", acceptEncoding)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func Test_ScratchOptions_FollowTheRole(t *testing.T) {
	options := func(mode config.ServiceMode, limit, objectStorage string) (segments.ScratchOptions, bool) {
		return scratchOptions(config.EnvVariables{
			ServiceMode: mode, ScratchDiskLimit: limit, ObjectStorageURL: objectStorage,
			ColdCacheMaxSizeMB: 100, QueryJobResultsTotalMB: 10, LogsDataDir: "/data",
		})
	}

	api, ok := options(config.ServiceModeAPI, "20Gi", "s3://bucket")
	require.True(t, ok)
	assert.Equal(t, segments.ScratchOptions{
		Size: "20Gi", DataDir: "/data", CacheMax: 100 << 20, Results: 10 << 20,
	}, api)

	worker, _ := options(config.ServiceModeWorker, "20Gi", "s3://bucket")
	assert.True(t, worker.WritesSegments)
	assert.Zero(t, worker.Results)
	worker, _ = options(config.ServiceModeWorker, "20Gi", "")
	assert.False(t, worker.WritesSegments, "without object storage its files are the only copy")

	querier, _ := options(config.ServiceModeQuerier, "20Gi", "s3://bucket")
	assert.True(t, querier.OneSpillingHandle)
	assert.Zero(t, querier.Results)

	for _, mode := range []config.ServiceMode{config.ServiceModeBroker, config.ServiceModeControlPlane} {
		_, ok = options(mode, "20Gi", "s3://bucket")
		assert.False(t, ok, mode)
	}
	_, ok = options(config.ServiceModeAPI, "", "s3://bucket")
	assert.False(t, ok)
}

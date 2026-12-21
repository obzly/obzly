package sharedconfig

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"obzly/internal/config"
	control_plane_services "obzly/internal/features/control_plane/services"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"
)

// A Site that already holds the current version gets 304 (nothing sealed,
// signed or sent) and its report is still recorded; a stale one gets the document.
func Test_GetDocument_WhenTheSiteHoldsTheCurrentVersion_Returns304AndRecordsTheReport(t *testing.T) {
	require.NoError(t, control_plane_services.GetSigningKeyService().EnsureActiveKey())
	ownKey := ownPublicKey(t)
	site := createTestSite(t, "http://127.0.0.1:1", ownKey)
	router := documentRouter(&Controller{})
	test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodGet, URL: "/api/v1/shared-config/" + site.ID,
		Headers: signedHeaders(t, site.ID, "", ownKey), ExpectedStatus: http.StatusOK,
	})
	version := loadSite(t, site.ID).SharedConfigVersion
	require.NotEmpty(t, version)

	current := signedHeaders(t, site.ID, version, ownKey)
	current["If-None-Match"] = `"` + version + `"`
	notModified := test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodGet, URL: "/api/v1/shared-config/" + site.ID, Headers: current,
		ExpectedStatus: http.StatusNotModified,
	})
	stale := signedHeaders(t, site.ID, "0abc", ownKey)
	stale["If-None-Match"] = `"0abc"`
	resent := test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodGet, URL: "/api/v1/shared-config/" + site.ID, Headers: stale,
		ExpectedStatus: http.StatusOK,
	})

	require.Empty(t, notModified.Body)
	require.NotEmpty(t, resent.Body)
	require.Equal(t, "0abc", loadSite(t, site.ID).SharedConfigAppliedVersion)
}

// The If-None-Match header alone (not the signed applied version) never earns a 304.
func Test_GetDocument_WhenIfNoneMatchDiffersFromTheSignedVersion_ServesTheDocument(t *testing.T) {
	require.NoError(t, control_plane_services.GetSigningKeyService().EnsureActiveKey())
	ownKey := ownPublicKey(t)
	site := createTestSite(t, "http://127.0.0.1:1", ownKey)
	router := documentRouter(&Controller{})
	test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodGet, URL: "/api/v1/shared-config/" + site.ID,
		Headers: signedHeaders(t, site.ID, "", ownKey), ExpectedStatus: http.StatusOK,
	})
	version := loadSite(t, site.ID).SharedConfigVersion

	headers := signedHeaders(t, site.ID, "", ownKey)
	headers["If-None-Match"] = `"` + version + `"`
	test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: http.MethodGet, URL: "/api/v1/shared-config/" + site.ID, Headers: headers,
		ExpectedStatus: http.StatusOK,
	})
}

// Many polls with nothing changed build the payload once; a changed channel
// rebuilds it and changes the version.
func Test_GetDocument_RepeatedPolls_BuildThePayloadOnceUntilSomethingChanges(t *testing.T) {
	require.NoError(t, control_plane_services.GetSigningKeyService().EnsureActiveKey())
	ownKey := ownPublicKey(t)
	site := createTestSite(t, "http://127.0.0.1:1", ownKey)
	router := documentRouter(&Controller{})
	poll := func(applied string) *test_utils.TestResponse {
		headers := signedHeaders(t, site.ID, applied, ownKey)
		if applied != "" {
			headers["If-None-Match"] = `"` + applied + `"`
		}
		return test_utils.MakeRequest(t, router, test_utils.RequestOptions{
			Method: http.MethodGet, URL: "/api/v1/shared-config/" + site.ID, Headers: headers,
		})
	}
	require.Equal(t, http.StatusOK, poll("").StatusCode)
	version := loadSite(t, site.ID).SharedConfigVersion

	before := payloads.buildCount()
	statuses := map[int]int{}
	for range 10 {
		statuses[poll(version).StatusCode]++
	}
	builds := payloads.buildCount() - before

	require.Equal(t, 10, statuses[http.StatusNotModified])
	// Other packages' tests may write shared_channels meanwhile; without the
	// cache this is 10.
	require.LessOrEqual(t, builds, int64(2))

	channel := SharedChannel{
		ID: uuid.New(), Name: "cache-" + uuid.NewString()[:8], Kind: "slack", ConfigEncrypted: encrypted(t, `{}`),
		Scope: Scope{AllSites: true}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	require.NoError(t, storage.GetDb().Create(&channel).Error)
	t.Cleanup(func() { storage.GetDb().Where("id = ?", channel.ID).Delete(&SharedChannel{}) })

	// 200: the Site's version is no longer the current one.
	require.Equal(t, http.StatusOK, poll(version).StatusCode)
}

// A Site's second request after applying (the one that reports it) is a
// 304 now, and the Site counts it as a fetch.
func Test_Refresh_WhenTheVersionIsUnchanged_GetsNotModifiedAndKeepsWhatItApplied(t *testing.T) {
	require.NoError(t, control_plane_services.GetSigningKeyService().EnsureActiveKey())
	cleanChannels(t)
	site := createTestSite(t, "http://127.0.0.1:1", ownPublicKey(t))
	var mu sync.Mutex
	var statuses []int
	controlPlane := gin.New()
	controlPlane.Use(func(c *gin.Context) {
		c.Next()
		if c.FullPath() == "/api/v1/shared-config/:siteId" {
			mu.Lock()
			statuses = append(statuses, c.Writer.Status())
			mu.Unlock()
		}
	})
	controlPlane.GET("/api/v1/shared-config/:siteId", (&Controller{}).GetDocument)
	controlPlane.GET("/api/v1/shared-config-key", (&Controller{}).GetKey)
	controlPlane.GET(jwksSuffix, func(c *gin.Context) {
		jwks, err := control_plane_services.GetSigningKeyService().JWKS()
		require.NoError(t, err)
		c.JSON(http.StatusOK, jwks)
	})
	server := httptest.NewServer(controlPlane)
	t.Cleanup(server.Close)
	env := config.EnvVariables{
		SiteID: site.ID, ControlPlaneIssuer: config.GetEnv().PublicURL, ControlPlaneJWKSURL: server.URL + jwksSuffix,
	}

	require.NoError(t, Refresh(t.Context(), env))
	first, err := AppliedState()
	require.NoError(t, err)
	// The replay guard keys on the signed second; a new second signs anew.
	time.Sleep(1100 * time.Millisecond)
	require.NoError(t, Refresh(t.Context(), env))

	state, err := AppliedState()
	require.NoError(t, err)
	require.Equal(t, first.Version, state.Version)
	require.True(t, state.FetchedAt.After(first.FetchedAt))
	require.Equal(t, []int{http.StatusOK, http.StatusNotModified, http.StatusNotModified}, statuses)
	require.True(t, siteStatus(t, site.ID).Current)
}

func encrypted(t *testing.T, plain string) string {
	t.Helper()
	value, err := secrets.Encrypt(plain)
	require.NoError(t, err)
	return value
}

func (c *payloadCache) buildCount() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.builds
}

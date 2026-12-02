package swaggerui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	_ "obzly/swagger"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_Handler_ServesTheUIAndTheAPIDescription(t *testing.T) {
	router := newRouter()

	index := get(router, "/api/v1/docs/swagger/index.html")
	require.Equal(t, http.StatusOK, index.Code)
	assert.Contains(t, index.Body.String(), "swagger-initializer.js")
	assert.NotContains(t, index.Body.String(), "<script>", "no inline script, so the app's CSP applies")

	doc := get(router, "/api/v1/docs/swagger/doc.json")
	require.Equal(t, http.StatusOK, doc.Code)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(doc.Body.Bytes(), &parsed))
	assert.Equal(t, "2.0", parsed["swagger"])
	assert.NotEmpty(t, parsed["paths"])

	initializer := get(router, "/api/v1/docs/swagger/swagger-initializer.js")
	require.Equal(t, http.StatusOK, initializer.Code)
	assert.Contains(t, initializer.Body.String(), `url: "doc.json"`)
	assert.NotContains(t, initializer.Body.String(), "petstore")

	bundle := get(router, "/api/v1/docs/swagger/swagger-ui-bundle.js")
	require.Equal(t, http.StatusOK, bundle.Code)
	assert.Contains(t, bundle.Header().Get("Content-Type"), "javascript")
}

func Test_Handler_Root_RedirectsToIndexWithoutALoop(t *testing.T) {
	router := newRouter()

	root := get(router, "/api/v1/docs/swagger/")

	require.Equal(t, http.StatusMovedPermanently, root.Code)
	assert.Equal(t, "/api/v1/docs/swagger/index.html", root.Header().Get("Location"))
}

func Test_Handler_UnknownFile_Is404(t *testing.T) {
	assert.Equal(t, http.StatusNotFound, get(newRouter(), "/api/v1/docs/swagger/nope.js").Code)
}

func newRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/v1/docs/swagger/*any", Handler())
	return router
}

func get(router *gin.Engine, path string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, path, nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

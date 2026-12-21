package control_plane_controllers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	control_plane_dto "obzly/internal/features/control_plane/dto"
	control_plane_models "obzly/internal/features/control_plane/models"
	control_plane_repositories "obzly/internal/features/control_plane/repositories"
	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
	users_repositories "obzly/internal/features/users/repositories"
	"obzly/internal/storage"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Removing a Site and registering its id again at another address would skip the
// root-only address change: both are root only, and the old key stays pinned.
func Test_SiteAdminAPI_DeleteAndRecreate_RootOnly(t *testing.T) {
	sites := &control_plane_repositories.SiteRepository{}
	id := "recreate-" + uuid.NewString()[:8]
	registerStatusSite(t, id, "https://"+id+".example.com", true)
	stored, err := sites.GetByID(id)
	require.NoError(t, err)
	stored.SharedConfigKey = "cGlubmVkLWtleQ=="
	require.NoError(t, sites.Update(stored))
	t.Cleanup(func() {
		_ = storage.GetDb().Where("id = ?", id).Delete(&control_plane_models.DeletedSite{}).Error
	})
	admin := siteAdminRouter(t, false)
	root := siteAdminRouter(t, true)
	path := "/api/v1/control-plane/admin/sites/" + id

	assert.Equal(t, http.StatusForbidden, siteRequest(t, admin, http.MethodDelete, path, nil).Code)
	still, err := sites.GetByID(id)
	require.NoError(t, err)
	require.NotNil(t, still, "a non-root admin's delete removes nothing")
	require.Equal(t, http.StatusOK, siteRequest(t, root, http.MethodDelete, path, nil).Code)

	request := control_plane_dto.CreateSiteRequestDTO{ID: id, Name: "Contoso", ApiURL: "https://fabrikam.example.com"}
	recorder := siteRequest(t, admin, http.MethodPost, "/api/v1/control-plane/admin/sites", request)
	assert.Equal(t, http.StatusForbidden, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "only the root admin can register it again")
	gone, err := sites.GetByID(id)
	require.NoError(t, err)
	require.Nil(t, gone)

	require.Equal(t, http.StatusOK,
		siteRequest(t, root, http.MethodPost, "/api/v1/control-plane/admin/sites", request).Code)
	recreated, err := sites.GetByID(id)
	require.NoError(t, err)
	assert.Equal(t, "cGlubmVkLWtleQ==", recreated.SharedConfigKey,
		"the new address must prove it holds the removed Site's key, or an admin accepts its own")
}

func Test_SiteAdminAPI_RelaySwitch_RootOnly(t *testing.T) {
	id := "relay-" + uuid.NewString()[:8]
	registerStatusSite(t, id, "https://"+id+".example.com", true)
	on := true
	request := control_plane_dto.UpdateSiteRequestDTO{
		Name: "Contoso", ApiURL: "https://" + id + ".example.com", Enabled: true, IngestRelay: &on,
	}
	path := "/api/v1/control-plane/admin/sites/" + id

	recorder := siteRequest(t, siteAdminRouter(t, false), http.MethodPut, path, request)
	assert.Equal(t, http.StatusForbidden, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "relay")
	assert.Equal(t, http.StatusOK, siteRequest(t, siteAdminRouter(t, true), http.MethodPut, path, request).Code)
	assert.Equal(t, http.StatusOK, siteRequest(t, siteAdminRouter(t, false), http.MethodPut, path, request).Code,
		"sending the current value is no switch")
}

// siteAdminRouter serves the Site admin routes as an admin with a users row, root or not.
func siteAdminRouter(t *testing.T, root bool) *gin.Engine {
	t.Helper()
	user := &users_models.User{
		ID: uuid.New(), Email: "site-admin-" + uuid.NewString() + "@example.com", Name: "Site Admin",
		PasswordCreationTime: time.Now().UTC(), Role: users_enums.UserRoleAdmin,
		Status: users_enums.UserStatusActive, CreatedAt: time.Now().UTC(),
	}
	require.NoError(t, (&users_repositories.UserRepository{}).CreateUser(user))
	user.IsRootAdmin = root
	gin.SetMode(gin.TestMode)
	router := gin.New()
	protected := router.Group("/api/v1", func(c *gin.Context) { c.Set("user", user); c.Next() })
	GetSiteController().RegisterRoutes(protected)
	return router
}

func siteRequest(t *testing.T, router *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, path, reader)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

package api_keys

import (
	"net/http"
	"testing"

	projects_controllers "obzly/internal/features/projects/controllers"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_CreateApiKey_WithoutScopes_IsIngestOnly(t *testing.T) {
	router, owner, projectID := scopesFixture(t, "Scopes Default")

	key := CreateTestApiKey("collector", projectID, owner, router)

	assert.Equal(t, Scopes{ScopeIngest}, key.Scopes)
	resolved, err := GetApiKeyService().ResolveProjectFromApiKey(key.Token)
	require.NoError(t, err)
	assert.True(t, resolved.HasScope(ScopeIngest))
	assert.False(t, resolved.HasScope(ScopeCloud))
}

func Test_CreateApiKey_WithTheCloudScope_ListsAndResolvesIt(t *testing.T) {
	router, owner, projectID := scopesFixture(t, "Scopes Cloud")

	key := CreateTestApiKeyWithScopes("Cloud probe", projectID, owner, router, ScopeCloud)

	assert.Equal(t, Scopes{ScopeIngest, ScopeCloud}, key.Scopes)
	var listed GetApiKeysResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/projects/api-keys/"+projectID.String(),
		"Bearer "+owner, http.StatusOK, &listed)
	require.Len(t, listed.ApiKeys, 1)
	assert.Equal(t, Scopes{ScopeIngest, ScopeCloud}, listed.ApiKeys[0].Scopes)

	resolved, err := GetApiKeyService().ResolveProjectFromApiKey(key.Token)
	require.NoError(t, err)
	assert.True(t, resolved.HasScope(ScopeCloud))
}

func Test_CreateApiKey_WithAnUnknownScope_ReturnsBadRequest(t *testing.T) {
	router, owner, projectID := scopesFixture(t, "Scopes Unknown")

	resp := test_utils.MakePostRequest(t, router, "/api/v1/projects/api-keys/"+projectID.String(), "Bearer "+owner,
		CreateApiKeyRequestDTO{Name: "reader", Scopes: []string{"query"}}, http.StatusBadRequest)
	assert.Contains(t, string(resp.Body), "unknown API key scope")
}

// A scope change applies to the next request (the cached entry is dropped)
// and is audited.
func Test_UpdateApiKey_ChangingScopes_TakesEffectAtOnceAndIsAudited(t *testing.T) {
	router, owner, projectID := scopesFixture(t, "Scopes Edit")
	key := CreateTestApiKeyWithScopes("Cloud probe", projectID, owner, router, ScopeCloud)
	service := GetApiKeyService()
	resolved, err := service.ResolveProjectFromApiKey(key.Token)
	require.NoError(t, err)
	require.True(t, resolved.HasScope(ScopeCloud))

	updateScopes(t, router, owner, key, []string{})
	resolved, err = service.ResolveProjectFromApiKey(key.Token)
	require.NoError(t, err)
	assert.True(t, resolved.IsValid)
	assert.False(t, resolved.HasScope(ScopeCloud))

	updateScopes(t, router, owner, key, []string{ScopeCloud})
	resolved, err = service.ResolveProjectFromApiKey(key.Token)
	require.NoError(t, err)
	assert.True(t, resolved.HasScope(ScopeCloud))

	var messages []string
	require.NoError(t, storage.GetDb().Table("audit_logs").Where("project_id = ? AND message LIKE ?",
		projectID, "API key scopes changed:%").Order("created_at").Pluck("message", &messages).Error)
	require.Len(t, messages, 2)
	assert.Contains(t, messages[0], "ingest cloud -> ingest")
	assert.Contains(t, messages[1], "ingest -> ingest cloud")
}

// Entries cached before the upgrade carry no scopes: the key is looked up
// again, so a deployed probe's key keeps its cloud scope.
func Test_ResolveProjectFromApiKey_WithAnEntryCachedBeforeScopes_ReadsTheScopesFromTheDatabase(t *testing.T) {
	router, owner, projectID := scopesFixture(t, "Scopes Old Cache Entry")
	key := CreateTestApiKeyWithScopes("Cloud probe", projectID, owner, router, ScopeCloud)
	service := GetApiKeyService()
	tokenHash := service.hashToken(key.Token)
	service.apiKeyCacheUtil.Set(tokenHash, &CachedApiKey{ID: key.ID, ProjectID: projectID, Status: ApiKeyStatusActive})
	service.localKeys.Delete(tokenHash)

	resolved, err := service.ResolveProjectFromApiKey(key.Token)

	require.NoError(t, err)
	assert.True(t, resolved.HasScope(ScopeCloud))
	cached := service.apiKeyCacheUtil.Get(tokenHash)
	require.NotNil(t, cached)
	assert.Equal(t, Scopes{ScopeIngest, ScopeCloud}, cached.Scopes)
}

func Test_VerifyApiKey_ReturnsTheKeysScopes(t *testing.T) {
	router, owner, projectID := scopesFixture(t, "Scopes Verify")
	key := CreateTestApiKeyWithScopes("Cloud probe", projectID, owner, router, ScopeCloud)

	var response VerifyApiKeyResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/projects/api-keys/"+projectID.String()+"/verify",
		"Bearer "+owner, VerifyApiKeyRequestDTO{Token: key.Token}, http.StatusOK, &response)

	assert.True(t, response.IsValid)
	assert.Equal(t, []string{ScopeIngest, ScopeCloud}, response.Scopes)
}

func Test_NormalizeScopes_AlwaysKeepsIngestInDisplayOrder(t *testing.T) {
	scopes, err := NormalizeScopes([]string{ScopeCloud, ScopeIngest, ScopeCloud})
	require.NoError(t, err)
	assert.Equal(t, Scopes{ScopeIngest, ScopeCloud}, scopes)

	scopes, err = NormalizeScopes([]string{ScopeRead, ScopeCloud})
	require.NoError(t, err)
	assert.Equal(t, Scopes{ScopeIngest, ScopeCloud, ScopeRead}, scopes)

	scopes, err = NormalizeScopes(nil)
	require.NoError(t, err)
	assert.Equal(t, Scopes{ScopeIngest}, scopes)
}

func scopesFixture(t *testing.T, name string) (router *gin.Engine, ownerToken string, projectID uuid.UUID) {
	t.Helper()
	engine := CreateApiKeyTestRouter(projects_controllers.GetProjectController())
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectViaAPI(name, owner, engine)
	return engine, owner.Token, project.ID
}

func updateScopes(t *testing.T, router *gin.Engine, ownerToken string, key *ApiKey, scopes []string) {
	t.Helper()
	test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method:         http.MethodPut,
		URL:            "/api/v1/projects/api-keys/" + key.ProjectID.String() + "/" + key.ID.String(),
		AuthToken:      "Bearer " + ownerToken,
		Body:           UpdateApiKeyRequestDTO{Scopes: &scopes, MFACode: users_testing.StepUpCodeForToken(ownerToken)},
		ExpectedStatus: http.StatusOK,
	})
}

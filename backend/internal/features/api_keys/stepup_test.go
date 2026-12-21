package api_keys

import (
	"net/http"
	"testing"

	projects_controllers "obzly/internal/features/projects/controllers"
	projects_testing "obzly/internal/features/projects/testing"
	users_dto "obzly/internal/features/users/dto"
	users_enums "obzly/internal/features/users/enums"
	users_repositories "obzly/internal/features/users/repositories"
	users_services "obzly/internal/features/users/services"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_CreateApiKey_WithoutMFACode_ReturnsUnprocessableAndCreatesNothing(t *testing.T) {
	router, owner, projectID := stepUpFixture(t)

	resp := test_utils.MakePostRequest(t, router, "/api/v1/projects/api-keys/"+projectID.String(),
		"Bearer "+owner.Token, CreateApiKeyRequestDTO{Name: "Contoso read", Scopes: []string{ScopeRead}},
		http.StatusUnprocessableEntity)

	assert.Contains(t, string(resp.Body), "mfaRequired")
	assert.Empty(t, listKeys(t, router, owner.Token, projectID))
}

func Test_CreateApiKey_WithWrongMFACode_ReturnsUnprocessable(t *testing.T) {
	router, owner, projectID := stepUpFixture(t)
	users_testing.EnableRealMFAForTestUser(owner.UserID, owner.Email)
	wrong := "000000"

	test_utils.MakePostRequest(t, router, "/api/v1/projects/api-keys/"+projectID.String(),
		"Bearer "+owner.Token, CreateApiKeyRequestDTO{Name: "Contoso", MFACode: &wrong},
		http.StatusUnprocessableEntity)

	assert.Empty(t, listKeys(t, router, owner.Token, projectID))
}

func Test_UpdateApiKey_StatusOrScopeChangeWithoutMFACode_ReturnsUnprocessable(t *testing.T) {
	router, owner, projectID := stepUpFixture(t)
	key := CreateTestApiKey("Fabrikam collector", projectID, owner.Token, router)
	url := "/api/v1/projects/api-keys/" + projectID.String() + "/" + key.ID.String()
	disabled := ApiKeyStatusDisabled
	scopes := []string{ScopeRead}

	test_utils.MakePutRequest(t, router, url, "Bearer "+owner.Token,
		UpdateApiKeyRequestDTO{Status: &disabled}, http.StatusUnprocessableEntity)
	test_utils.MakePutRequest(t, router, url, "Bearer "+owner.Token,
		UpdateApiKeyRequestDTO{Scopes: &scopes}, http.StatusUnprocessableEntity)

	stored, err := GetApiKeyService().apiKeyRepository.GetApiKeyByID(key.ID)
	require.NoError(t, err)
	assert.Equal(t, ApiKeyStatusActive, stored.Status)
	assert.Equal(t, Scopes{ScopeIngest}, stored.Scopes)
}

func Test_UpdateApiKey_RenameOnly_NeedsNoMFACode(t *testing.T) {
	router, owner, projectID := stepUpFixture(t)
	key := CreateTestApiKey("Fabrikam collector", projectID, owner.Token, router)
	name := "Fabrikam collector (eu)"

	test_utils.MakePutRequest(t, router, "/api/v1/projects/api-keys/"+projectID.String()+"/"+key.ID.String(),
		"Bearer "+owner.Token, UpdateApiKeyRequestDTO{Name: &name}, http.StatusOK)
}

func Test_UpdateApiKey_WithUnknownStatus_ReturnsBadRequest(t *testing.T) {
	router, owner, projectID := stepUpFixture(t)
	key := CreateTestApiKey("Fabrikam collector", projectID, owner.Token, router)
	status := ApiKeyStatus("SUSPENDED")

	resp := test_utils.MakePutRequest(t, router,
		"/api/v1/projects/api-keys/"+projectID.String()+"/"+key.ID.String(), "Bearer "+owner.Token,
		UpdateApiKeyRequestDTO{Status: &status, MFACode: users_testing.StepUpCodeForToken(owner.Token)},
		http.StatusBadRequest)

	assert.Contains(t, string(resp.Body), ErrInvalidStatus.Error())
	stored, err := GetApiKeyService().apiKeyRepository.GetApiKeyByID(key.ID)
	require.NoError(t, err)
	assert.Equal(t, ApiKeyStatusActive, stored.Status)
}

// An identity provider verified MFA and there's no local authenticator: a
// fresh sign-in is the step-up.
func Test_CreateApiKey_WithRecentIdPMFASession_CreatesTheKey(t *testing.T) {
	router := CreateApiKeyTestRouter(projects_controllers.GetProjectController())
	owner := sessionWithOrigin(t, users_services.AuthOriginSSOIdPMFA, nil)
	project, _ := projects_testing.CreateTestProjectViaAPI("Step-up IdP", owner, router)

	test_utils.MakePostRequest(t, router, "/api/v1/projects/api-keys/"+project.ID.String(),
		"Bearer "+owner.Token, CreateApiKeyRequestDTO{Name: "Contoso"}, http.StatusOK)
}

// A control-plane session's step-up was checked by the control plane's proxy,
// where the user's authenticator is.
func Test_CreateApiKey_WithControlPlaneSession_CreatesTheKey(t *testing.T) {
	router := CreateApiKeyTestRouter(projects_controllers.GetProjectController())
	owner := sessionWithOrigin(t, users_services.AuthOriginControlPlane, []string{"mfa"})
	project, _ := projects_testing.CreateTestProjectViaAPI("Step-up CP", owner, router)

	test_utils.MakePostRequest(t, router, "/api/v1/projects/api-keys/"+project.ID.String(),
		"Bearer "+owner.Token, CreateApiKeyRequestDTO{Name: "Contoso"}, http.StatusOK)
}

func stepUpFixture(t *testing.T) (*gin.Engine, *users_dto.SignInResponseDTO, uuid.UUID) {
	t.Helper()
	router := CreateApiKeyTestRouter(projects_controllers.GetProjectController())
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectViaAPI("Step-up", owner, router)
	return router, owner, project.ID
}

// sessionWithOrigin signs in a user without a local authenticator through
// origin (an IdP that enforced MFA, or a control-plane exchange).
func sessionWithOrigin(t *testing.T, origin string, amr []string) *users_dto.SignInResponseDTO {
	t.Helper()
	signIn := users_testing.CreateTestUserWithoutMFA(users_enums.UserRoleMember)
	user, err := (&users_repositories.UserRepository{}).GetUserByID(signIn.UserID)
	require.NoError(t, err)
	claims := map[string]any{users_services.AuthOriginClaim: origin}
	if amr != nil {
		claims["amr"] = amr
	}
	session, err := users_services.GetUserService().GenerateAccessTokenWithOptions(user,
		users_services.AccessTokenOptions{ExtraClaims: claims})
	require.NoError(t, err)
	session.Email = signIn.Email
	return session
}

func listKeys(t *testing.T, router *gin.Engine, token string, projectID uuid.UUID) []*ApiKey {
	t.Helper()
	var listed GetApiKeysResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/projects/api-keys/"+projectID.String(),
		"Bearer "+token, http.StatusOK, &listed)
	return listed.ApiKeys
}

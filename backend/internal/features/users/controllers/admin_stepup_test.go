package users_controllers

import (
	"net/http"
	"testing"

	users_dto "obzly/internal/features/users/dto"
	users_enums "obzly/internal/features/users/enums"
	users_repositories "obzly/internal/features/users/repositories"
	sso_dto "obzly/internal/features/users/sso/dto"
	sso_models "obzly/internal/features/users/sso/models"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stolen admin session alone must not change roles, reset MFA or set
// passwords: each needs the admin's current code.
func Test_AdminAccountActions_WithoutOrWithWrongMFACode_ReturnUnprocessableAndChangeNothing(t *testing.T) {
	router := createManagementTestRouter()
	admin := users_testing.CreateTestUser(users_enums.UserRoleAdmin)
	target := users_testing.CreateTestUser(users_enums.UserRoleMember)
	users_testing.EnableRealMFAForTestUser(admin.UserID, admin.Email)
	wrong := "000000"
	base := "/api/v1/users/" + target.UserID.String()

	for _, code := range []*string{nil, &wrong} {
		test_utils.MakePutRequest(t, router, base+"/role", "Bearer "+admin.Token,
			users_dto.ChangeUserRoleRequestDTO{Role: users_enums.UserRoleMember, MFACode: code},
			http.StatusUnprocessableEntity)
		test_utils.MakePostRequest(t, router, base+"/set-password", "Bearer "+admin.Token,
			users_dto.SetUserPasswordRequestDTO{Password: "contoso-password-123", MFACode: code},
			http.StatusUnprocessableEntity)
		test_utils.MakePostRequest(t, router, base+"/reset-mfa", "Bearer "+admin.Token,
			users_dto.ResetUserMFARequestDTO{MFACode: code}, http.StatusUnprocessableEntity)
	}
	// No body at all, as before this release.
	test_utils.MakePostRequest(t, router, base+"/reset-mfa", "Bearer "+admin.Token, nil,
		http.StatusUnprocessableEntity)

	stored, err := (&users_repositories.UserRepository{}).GetUserByID(target.UserID)
	require.NoError(t, err)
	assert.True(t, stored.MFAEnabled, "MFA not reset")
	assert.Equal(t, "$2a$10$test", *stored.HashedPassword, "password not set")

	test_utils.MakePostRequest(t, router, base+"/reset-mfa", "Bearer "+admin.Token,
		resetMFARequest(admin.Token), http.StatusOK)
}

func Test_SaveSSOConnector_WithoutMFACode_ReturnsUnprocessable(t *testing.T) {
	router := createSSOTestRouter()
	root := users_testing.ReacreateInitAdminAndGetAccess()
	users_testing.EnableRealMFAForTestUser(root.UserID, "root-admin")
	fake := newFakeOIDCServer(t, "client-1")
	request := sso_dto.CreateConnectorRequestDTO{
		Name: "Fabrikam", ProviderType: sso_models.ProviderTypeGenericOIDC, IssuerURL: fake.Server.URL,
		ClientID: fake.ClientID, ClientSecret: "shh", ButtonLabel: "Continue with Fabrikam", Enabled: true,
	}

	test_utils.MakePostRequest(t, router, "/api/v1/sso/connectors", "Bearer "+root.Token, request,
		http.StatusUnprocessableEntity)

	request.MFACode = stepUp(root.Token)
	var created sso_dto.ConnectorResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/sso/connectors", "Bearer "+root.Token, request,
		http.StatusOK, &created)
	update := sso_dto.UpdateConnectorRequestDTO{
		Name: "Fabrikam", ProviderType: sso_models.ProviderTypeGenericOIDC, IssuerURL: fake.Server.URL,
		ClientID: fake.ClientID, ButtonLabel: "Continue with Fabrikam", Enabled: false,
	}
	test_utils.MakePutRequest(t, router, "/api/v1/sso/connectors/"+created.ID.String(), "Bearer "+root.Token,
		update, http.StatusUnprocessableEntity)
}

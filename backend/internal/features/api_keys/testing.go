package api_keys

import (
	"encoding/json"
	"fmt"
	"net/http"

	projects_testing "obzly/internal/features/projects/testing"
	users_testing "obzly/internal/features/users/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func CreateApiKeyTestRouter(additionalControllers ...projects_testing.ControllerInterface) *gin.Engine {
	controllers := []projects_testing.ControllerInterface{GetApiKeyController()}
	controllers = append(controllers, additionalControllers...)
	return projects_testing.CreateTestRouter(controllers...)
}

func CreateTestApiKey(name string, projectID uuid.UUID, ownerToken string, router *gin.Engine) *ApiKey {
	return CreateTestApiKeyWithScopes(name, projectID, ownerToken, router)
}

// CreateTestApiKeyWithScopes creates a key with scopes beyond ingest (ScopeCloud).
func CreateTestApiKeyWithScopes(
	name string, projectID uuid.UUID, ownerToken string, router *gin.Engine, scopes ...string,
) *ApiKey {
	request := CreateApiKeyRequestDTO{
		Name:    name,
		Scopes:  scopes,
		MFACode: users_testing.StepUpCodeForToken(ownerToken),
	}

	w := projects_testing.MakeAPIRequest(
		router,
		"POST",
		"/api/v1/projects/api-keys/"+projectID.String(),
		"Bearer "+ownerToken,
		request,
	)

	if w.Code != http.StatusOK {
		fmt.Printf("Failed to create API key. Status: %d, Body: %s\n", w.Code, w.Body.String())
		panic("Failed to create API key via API")
	}

	var response ApiKey
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		panic(err)
	}

	return &response
}

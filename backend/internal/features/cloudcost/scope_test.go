package cloudcost

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/features/api_keys"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

// A plain ingest key, the kind every collector holds, can't replace cost data.
func Test_CostAndAdviceReceivers_WithAKeyWithoutTheCloudScope_Return403NamingTheScope(t *testing.T) {
	f := newFixture(t, "Cost scope refused")
	ingestOnly := api_keys.CreateTestApiKey("collector", f.project, f.user.Token, f.router)
	connection := uuid.New()

	answer := f.send(t, ingestOnly.Token, batch(connection, spec.CostSourceAPI, "2026-11-01", "2026-11-01",
		row("2026-11-01", "111111111111", "Amazon EC2", "us-east-1", "USD", 1_000_000, 1_000_000)),
		http.StatusForbidden)
	assert.Contains(t, answer["error"], `"cloud" scope`)

	f.progress(t, http.MethodGet, "?connection="+connection.String(), ingestOnly.Token, nil, http.StatusForbidden)
	f.progress(t, http.MethodPut, "", ingestOnly.Token,
		spec.CostProgress{ConnectionID: connection.String(), Retired: true}, http.StatusForbidden)
	assert.Zero(t, f.count(t, "cloud_cost_retired"), "a refused key retires nothing")

	recorder := postAdvice(f, ingestOnly.Token, adviceBatch(connection, testNow, allOK(), instanceRec()))
	require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
	assert.Contains(t, recorder.Body.String(), `\"cloud\" scope`)
}

// Turning the scope on or off for a key applies to its next batch.
func Test_CostReceiver_AfterTheCloudScopeIsEdited_FollowsTheKeysScopes(t *testing.T) {
	f := newFixture(t, "Cost scope edit")
	key := api_keys.CreateTestApiKey("Cloud probe", f.project, f.user.Token, f.router)
	connection := uuid.New()
	send := func(status int) {
		f.send(t, key.Token, batch(connection, spec.CostSourceAPI, "2026-11-01", "2026-11-01",
			row("2026-11-01", "111111111111", "Amazon EC2", "us-east-1", "USD", 1_000_000, 1_000_000)), status)
	}
	setScopes := func(scopes []string) {
		test_utils.MakeRequest(t, f.router, test_utils.RequestOptions{
			Method: http.MethodPut, URL: "/api/v1/projects/api-keys/" + f.project.String() + "/" + key.ID.String(),
			AuthToken: f.auth, ExpectedStatus: http.StatusOK,
			Body: api_keys.UpdateApiKeyRequestDTO{
				Scopes: &scopes, MFACode: users_testing.StepUpCodeForToken(f.user.Token),
			},
		})
	}

	send(http.StatusForbidden)
	setScopes([]string{api_keys.ScopeCloud})
	send(http.StatusOK)
	setScopes([]string{})
	send(http.StatusForbidden)
}

func postAdvice(f *fixture, apiKey string, advice spec.AdviceBatch) *httptest.ResponseRecorder {
	var body bytes.Buffer
	writer := gzip.NewWriter(&body)
	_ = json.NewEncoder(writer).Encode(advice)
	_ = writer.Close()
	request := httptest.NewRequest(http.MethodPost, "/v1/cloud/advice", &body)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Content-Encoding", "gzip")
	request.Header.Set("X-API-Key", apiKey)
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	return recorder
}

package aiusage_tests

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"obzly/internal/features/aicontent"
	"obzly/internal/features/aiusage"
	logs_core "obzly/internal/features/logs/core"
	projects_testing "obzly/internal/features/projects/testing"
	spans_core "obzly/internal/features/spans/core"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_AISettings_OwnerSavesAndMembersRead_InvalidValuesRefused(t *testing.T) {
	router := createRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	member := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("AI settings "+uuid.NewString()[:8], owner.Token, router)
	projects_testing.AddMemberToProject(project, member, users_enums.ProjectRoleMember, owner.Token, router)
	settingsURL := "/api/v1/projects/" + project.ID.String() + "/ai-settings"
	t.Cleanup(func() { aicontent.ForgetCached(project.ID) })

	var defaults aicontent.Settings
	test_utils.MakeGetRequestAndUnmarshal(t, router, settingsURL, "Bearer "+member.Token, http.StatusOK, &defaults)
	assert.False(t, defaults.CaptureContent, "off until a project turns it on")
	assert.True(t, defaults.RedactContent)
	assert.Equal(t, 7, defaults.ContentRetentionDays)

	request := aicontent.SettingsRequest{
		CaptureContent: true, ContentSamplePercent: 25, ContentRetentionDays: 3, RedactContent: true,
		CustomerAttribute: "tenant.id", FeatureAttribute: "app.feature",
	}
	test_utils.MakePutRequest(t, router, settingsURL, "Bearer "+member.Token, request, http.StatusForbidden)
	var saved aicontent.Settings
	test_utils.MakePutRequestAndUnmarshal(t, router, settingsURL, "Bearer "+owner.Token, request, http.StatusOK, &saved)
	assert.Equal(t, "tenant_id", saved.CustomerAttribute, "stored as spans keep it")
	assert.Equal(t, "app_feature", saved.FeatureAttribute)

	var read aicontent.Settings
	test_utils.MakeGetRequestAndUnmarshal(t, router, settingsURL, "Bearer "+member.Token, http.StatusOK, &read)
	assert.True(t, read.CaptureContent)
	assert.Equal(t, 25, read.ContentSamplePercent)

	for _, invalid := range []aicontent.SettingsRequest{
		{ContentSamplePercent: 0, ContentRetentionDays: 7},
		{ContentSamplePercent: 50, ContentRetentionDays: 31},
		{ContentSamplePercent: 50, ContentRetentionDays: 7, CustomerAttribute: "..."},
	} {
		test_utils.MakePutRequest(t, router, settingsURL, "Bearer "+owner.Token, invalid, http.StatusBadRequest)
	}
}

func Test_AIContent_KeptForATrace_OnlyManagersReadIt(t *testing.T) {
	router := createRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	member := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("AI content "+uuid.NewString()[:8], owner.Token, router)
	projects_testing.AddMemberToProject(project, member, users_enums.ProjectRoleMember, owner.Token, router)
	_, err := aicontent.Save(project.ID, aicontent.SettingsRequest{
		CaptureContent: true, ContentSamplePercent: 100, ContentRetentionDays: 7, RedactContent: true,
	}, owner.UserID)
	require.NoError(t, err)
	t.Cleanup(func() { aicontent.ForgetCached(project.ID) })

	traceID := strings.ReplaceAll(uuid.NewString(), "-", "")
	span := &spans_core.Span{
		TraceID: traceID, SpanID: "00f067aa0ba902b7", ServiceName: "support-bot", StartTime: time.Now().UTC(),
		Attributes: map[string]any{
			"gen_ai_operation_name": "chat", "gen_ai_request_model": "claude-sonnet-4-5",
			"gen_ai_input_messages":  "Refund order 42 for a.rivera@example.com",
			"gen_ai_output_messages": "Refunded.",
		},
	}
	items := aicontent.ExtractFromSpans(project.ID, []*spans_core.Span{span})
	require.NoError(t, aicontent.Queue(project.ID, items))
	require.NoError(t, logs_core.GetAIContentRepository().ForceFlush())

	params := url.Values{"traceId": {traceID}}
	now := time.Now().UTC()
	params.Set("from", now.Add(-time.Hour).Format(time.RFC3339))
	params.Set("to", now.Add(time.Minute).Format(time.RFC3339))
	contentURL := "/api/v1/projects/" + project.ID.String() + "/ai-content?" + params.Encode()

	test_utils.MakeGetRequest(t, router, contentURL, "Bearer "+member.Token, http.StatusForbidden)
	var response aiusage.ContentResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, contentURL, "Bearer "+owner.Token, http.StatusOK, &response)
	require.Len(t, response.Items, 1)
	item := response.Items[0]
	assert.Equal(t, "Refund order 42 for [EMAIL]", item.Fields[aicontent.FieldInput])
	assert.Equal(t, "Refunded.", item.Fields[aicontent.FieldOutput])
	assert.Equal(t, "claude-sonnet-4-5", item.Model)
	assert.True(t, item.Redacted)

	test_utils.MakeDeleteRequest(t, router, "/api/v1/projects/"+project.ID.String()+"/ai-content",
		"Bearer "+owner.Token, http.StatusOK)
	var after aiusage.ContentResponseDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, contentURL, "Bearer "+owner.Token, http.StatusOK, &after)
	assert.Empty(t, after.Items)

	test_utils.MakeGetRequest(t, router, strings.Replace(contentURL, traceID, "x'--", 1), "Bearer "+owner.Token,
		http.StatusBadRequest)
}

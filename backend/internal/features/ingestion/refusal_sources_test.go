package ingestion

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Refused log records are counted per source (the status's identity, so they match its sources)
// across replicas, and the detail keeps each source's newest samples: what a blank message was
// made of, and the fields that place it.
func Test_RefusedLogs_StatusNamesTheSources_DetailKeepsTheirNewestSamples(t *testing.T) {
	now := time.Now().UTC()
	router, project, ownerToken := newStatusRouter(t, func() time.Time { return now })
	replicaA, replicaB := newTestTracker(func() time.Time { return now }), newTestTracker(func() time.Time { return now })
	pod := func(workload, podName string) map[string]any {
		return map[string]any{
			"k8s_cluster_name": "contoso-prod", "k8s_namespace_name": "shop",
			"k8s_deployment_name": workload, "k8s_pod_name": podName, "log_iostream": "stdout",
		}
	}
	blank := func(message string, fields map[string]any) RefusedLog {
		return RefusedLog{Timestamp: "2026-12-04T05:00:00Z", Level: "info", Message: message, Fields: fields}
	}
	var checkout []RefusedLog
	for i := range 7 {
		checkout = append(checkout, blank(strings.Repeat(" ", i), pod("checkout", "checkout-7d9f-abcde")))
	}
	replicaA.Refused(project.ID, SignalLogs, logs_core.ErrorMessageEmpty, 9)
	replicaA.RefusedLogs(project.ID, logs_core.ErrorMessageEmpty, checkout[:4])
	replicaB.RefusedLogs(project.ID, logs_core.ErrorMessageEmpty, checkout[4:])
	replicaB.RefusedLogs(project.ID, logs_core.ErrorMessageEmpty,
		[]RefusedLog{
			blank("\t", pod("payments", "payments-5c6b-fghij")), blank("\t", pod("payments", "payments-5c6b-fghij")),
			blank("", nil),
		})
	require.NoError(t, replicaA.Flush(context.Background()))
	require.NoError(t, replicaB.Flush(context.Background()))
	// A later window's sample is newer: it comes first.
	now = now.Add(time.Second)
	replicaA.RefusedLogs(project.ID, logs_core.ErrorMessageEmpty, []RefusedLog{blank("\n", pod("checkout", "checkout-7d9f-abcde"))})
	require.NoError(t, replicaA.Flush(context.Background()))

	var status IngestionStatusDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, statusURL(project.ID), "Bearer "+ownerToken,
		http.StatusOK, &status)
	var detail RefusalDetailDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, refusalURL(project.ID, "logs", logs_core.ErrorMessageEmpty),
		"Bearer "+ownerToken, http.StatusOK, &detail)

	require.Len(t, status.Refused, 1)
	sources := status.Refused[0].Sources
	require.Len(t, sources, 3)
	assert.Equal(t, "checkout", sources[0].Name)
	assert.EqualValues(t, 8, sources[0].Count, "replicas and windows add up")
	assert.Equal(t, "deployment", sources[0].Location.WorkloadKind)
	assert.EqualValues(t, 2, sources[1].Count)

	assert.EqualValues(t, 9, detail.Count)
	assert.EqualValues(t, 11, detail.Attributed)
	require.Len(t, detail.Sources, 3)
	samples := detail.Sources[0].Samples
	require.Len(t, samples, samplesKept, "the newest five of the hour")
	assert.Equal(t, "1 newline", samples[0].Blank, "newest first")
	assert.Equal(t, "checkout-7d9f-abcde", samples[0].Fields["k8s_pod_name"])
	assert.Equal(t, "info", samples[0].Level)
	assert.Empty(t, samples[0].Message)
	assert.Equal(t, "1 tab", detail.Sources[1].Samples[0].Blank)
	assert.Equal(t, IdentifiedByUnknown, detail.Sources[2].IdentifiedBy, "a record with no fields")
}

func Test_GetRefusalDetail_ChecksTheQueryAndTheRole(t *testing.T) {
	router, project, ownerToken := newStatusRouter(t, func() time.Time { return time.Now().UTC() })
	outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)

	test_utils.MakeGetRequest(t, router, refusalURL(project.ID, "logs", logs_core.ErrorMessageEmpty),
		"Bearer "+outsider.Token, http.StatusForbidden)
	test_utils.MakeGetRequest(t, router, refusalURL(project.ID, "events", logs_core.ErrorMessageEmpty),
		"Bearer "+ownerToken, http.StatusBadRequest)
	test_utils.MakeGetRequest(t, router, refusalURL(project.ID, "logs", "not a code"),
		"Bearer "+ownerToken, http.StatusBadRequest)
	var empty RefusalDetailDTO
	test_utils.MakeGetRequestAndUnmarshal(t, router, refusalURL(project.ID, "logs", logs_core.ErrorMessageEmpty),
		"Bearer "+ownerToken, http.StatusOK, &empty)
	assert.Empty(t, empty.Sources)
	assert.Zero(t, empty.Count)
}

func Test_SampleOf_CapsFieldsAndTexts(t *testing.T) {
	fields := map[string]any{}
	for i := range 30 {
		fields["field_"+string(rune('a'+i%26))+strings.Repeat("x", i/26)] = strings.Repeat("v", 500)
	}

	sample := sampleOf(RefusedLog{Message: strings.Repeat("é", 300), Fields: fields}, time.Now().UTC())

	assert.Len(t, sample.Fields, maxSampleFields)
	for _, value := range sample.Fields {
		assert.LessOrEqual(t, len(value), maxSampleText+len("…"))
	}
	assert.True(t, strings.HasSuffix(sample.Message, "…"))
	assert.Equal(t, 600, sample.MessageBytes)
	assert.Equal(t, "2 spaces, 1 tab, 1 newline", describeBlank("  \t\n"))
}

func refusalURL(projectID uuid.UUID, signal, reason string) string {
	return "/api/v1/projects/" + projectID.String() + "/ingestion-refusals?signal=" + signal + "&reason=" +
		strings.ReplaceAll(reason, " ", "%20")
}

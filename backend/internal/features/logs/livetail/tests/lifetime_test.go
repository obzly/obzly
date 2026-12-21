package logs_livetail_tests

import (
	"bufio"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	logs_livetail "obzly/internal/features/logs/livetail"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Access was checked only when a tail opened: a removed member kept
// watching the project's logs for as long as the tab stayed open.
func Test_Tail_WhenTheViewerIsRemovedFromTheProject_EndsAsForbidden(t *testing.T) {
	t.Cleanup(logs_livetail.SetTimingForTest(200*time.Millisecond, time.Hour))
	router := createLiveTailTestRouter()
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	viewer := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken(
		fmt.Sprintf("Live Tail Recheck %s", uuid.NewString()[:8]), owner.Token, router)
	projects_testing.AddMemberToProject(project, viewer, users_enums.ProjectRoleViewer, owner.Token, router)

	reader, cancel := startTail(t, server.URL, project.ID.String(), viewer.Token, nil)
	defer cancel()
	assert.Equal(t, "heartbeat", readFrame(t, reader, 5*time.Second).Type, "still a member")

	projects_testing.RemoveMemberFromProject(project, viewer.UserID, owner.Token, router)

	end := readUntilEnd(t, reader)
	assert.Equal(t, "forbidden", end.Reason)
}

// A tail has a maximum life; the client reconnects, signing in again.
func Test_Tail_AfterItsMaximumAge_EndsForAReconnect(t *testing.T) {
	t.Cleanup(logs_livetail.SetTimingForTest(100*time.Millisecond, 700*time.Millisecond))
	router := createLiveTailTestRouter()
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken(
		fmt.Sprintf("Live Tail Max Age %s", uuid.NewString()[:8]), owner.Token, router)

	started := time.Now().UTC()
	reader, cancel := startTail(t, server.URL, project.ID.String(), owner.Token, nil)
	defer cancel()

	end := readUntilEnd(t, reader)
	assert.Equal(t, "max_age", end.Reason)
	assert.GreaterOrEqual(t, time.Since(started), 700*time.Millisecond)
	_, err := reader.ReadString('\n')
	require.Error(t, err, "the stream closes after the end frame")
}

func readUntilEnd(t *testing.T, reader *bufio.Reader) tailFrame {
	t.Helper()
	for range 100 {
		frame := readFrame(t, reader, 5*time.Second)
		if frame.Type == "end" {
			return frame
		}
		require.Equal(t, "heartbeat", frame.Type)
	}
	t.Fatal("the tail never ended")
	return tailFrame{}
}

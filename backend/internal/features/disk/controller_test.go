package disk_test

import (
	"net/http"
	"testing"

	"obzly/internal/features/disk"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"
)

// The data volume's size and free space are for administrators.
func Test_GetDiskUsage_WhenNotAdmin_ReturnsForbidden(t *testing.T) {
	router := projects_testing.CreateTestRouter(disk.GetDiskController())
	member := users_testing.CreateTestUser(users_enums.UserRoleMember)
	admin := users_testing.CreateTestUser(users_enums.UserRoleAdmin)

	test_utils.MakeGetRequest(t, router, "/api/v1/disk/usage", "Bearer "+member.Token, http.StatusForbidden)
	test_utils.MakeGetRequest(t, router, "/api/v1/disk/usage", "Bearer "+admin.Token, http.StatusOK)
}

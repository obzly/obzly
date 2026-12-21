package organizations_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"obzly/internal/features/organizations"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Members of a team with Site-wide ADMIN are Site admins (they can reset
// passwords and MFA there), so adding one is root-only, like the grant itself.
// Taking members off stays with the organization's admins.
func Test_AddTeamMember_ToTeamWithSiteWideAdmin_OnlyRootAdmin(t *testing.T) {
	router := projects_testing.CreateTestRouter(projects_controllers.GetProjectController(),
		projects_controllers.GetMembershipController(), organizations.GetController())
	globalAdmin := users_testing.CreateTestUser(users_enums.UserRoleAdmin)
	orgAdmin := users_testing.CreateTestUser(users_enums.UserRoleMember)
	member := users_testing.CreateTestUser(users_enums.UserRoleMember)

	var org organizations.Organization
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/orgs", "Bearer "+globalAdmin.Token,
		organizations.OrgRequest{Name: "Contoso", Slug: "contoso-" + uuid.NewString()[:8]}, http.StatusOK, &org)
	base := "/api/v1/orgs/" + org.ID.String()
	t.Cleanup(func() { test_utils.MakeDeleteRequest(t, router, base, "Bearer "+globalAdmin.Token, http.StatusOK) })
	for _, user := range []struct {
		id   uuid.UUID
		role string
	}{{orgAdmin.UserID, organizations.RoleAdmin}, {member.UserID, organizations.RoleMember}} {
		test_utils.MakePostRequest(t, router, base+"/members", "Bearer "+globalAdmin.Token,
			organizations.MemberRequest{UserID: &user.id, Role: user.role}, http.StatusOK)
	}
	teamName := "Platform " + uuid.NewString()[:8]
	var team organizations.Team
	test_utils.MakePostRequestAndUnmarshal(t, router, base+"/teams", "Bearer "+orgAdmin.Token,
		organizations.TeamRequest{Name: teamName}, http.StatusOK, &team)
	grantSiteWideAdmin(t, team.ID)
	members := base + "/teams/" + team.ID.String() + "/members"

	resp := test_utils.MakePostRequest(t, router, members, "Bearer "+orgAdmin.Token,
		organizations.MemberRequest{UserID: &member.UserID}, http.StatusForbidden)
	assert.Contains(t, string(resp.Body), "root admin")
	// A global admin owns the organization they created, and still may not.
	test_utils.MakePostRequest(t, router, members, "Bearer "+globalAdmin.Token,
		organizations.MemberRequest{UserID: &member.UserID}, http.StatusForbidden)
	assert.Empty(t, teamMembers(t, team.ID))

	root := users_testing.ReacreateInitAdminAndGetAccess()
	test_utils.MakePostRequest(t, router, members, "Bearer "+root.Token,
		organizations.MemberRequest{UserID: &member.UserID}, http.StatusOK)
	assert.Equal(t, []uuid.UUID{member.UserID}, teamMembers(t, team.ID))

	test_utils.MakeDeleteRequest(t, router, members+"/"+member.UserID.String(), "Bearer "+orgAdmin.Token,
		http.StatusOK)
	assert.Empty(t, teamMembers(t, team.ID))
	assert.Equal(t, 2, auditCount(t, "Team member % (team "+teamName+" holds Site-wide Admin)"))
}

// An organization's SCIM token is no way around it: the IdP can't add anyone
// to such a team, but can still take members off.
func Test_SCIMGroupMembers_OnTeamWithSiteWideAdmin_RefusesAddsKeepsRemoves(t *testing.T) {
	router, base, admin := scimSetup(t)
	scim := scimClient{t, router, createSCIMToken(t, router, base, admin.Token)}
	newUser := func(name string) string {
		email := name + "-" + uuid.NewString()[:8] + "@example.com"
		return scim.do("POST", "/Users", json.RawMessage(`{"userName": "`+email+`", "active": true}`), 201)["id"].(string)
	}
	kept, added := newUser("kept"), newUser("added")
	groupName := "Site admins " + uuid.NewString()[:6]
	groupID := scim.do("POST", "/Groups", json.RawMessage(`{"displayName": "`+groupName+`",
		"members": [{"value": "`+kept+`"}]}`), 201)["id"].(string)
	teamID := uuid.MustParse(groupID)
	grantSiteWideAdmin(t, teamID)

	scim.do("PATCH", "/Groups/"+groupID, json.RawMessage(`{
		"Operations": [{"op": "add", "path": "members", "value": [{"value": "`+added+`"}]}]}`), 403)
	scim.do("PUT", "/Groups/"+groupID, json.RawMessage(`{"displayName": "`+groupName+`",
		"members": [{"value": "`+kept+`"}, {"value": "`+added+`"}]}`), 403)
	assert.Equal(t, []uuid.UUID{uuid.MustParse(kept)}, teamMembers(t, teamID))
	assert.Equal(t, 2, auditCount(t, "SCIM (test): refused adding 1 member(s) to team "+groupName+"%"))

	group := scim.do("PATCH", "/Groups/"+groupID, json.RawMessage(`{
		"Operations": [{"op": "remove", "path": "members[value eq \"`+kept+`\"]"}]}`), 200)
	assert.Empty(t, group["members"])
	assert.Empty(t, teamMembers(t, teamID))
}

// A changed email could be anyone's; a verified one links accounts on Sites.
func Test_SCIMUpdateUser_ChangingTheEmail_LeavesItUnverified(t *testing.T) {
	router, base, admin := scimSetup(t)
	scim := scimClient{t, router, createSCIMToken(t, router, base, admin.Token)}
	email := "fabrikam-" + uuid.NewString()[:8] + "@example.com"
	id := scim.do("POST", "/Users", json.RawMessage(`{"userName": "`+email+`", "active": true}`), 201)["id"].(string)
	require.True(t, getAccount(t, id).EmailVerified)

	changed := "renamed-" + email
	scim.do("PUT", "/Users/"+id, json.RawMessage(`{"userName": "`+changed+`", "active": true}`), 200)

	account := getAccount(t, id)
	assert.Equal(t, changed, account.Email)
	assert.False(t, account.EmailVerified)
}

func grantSiteWideAdmin(t *testing.T, teamID uuid.UUID) {
	t.Helper()
	require.NoError(t, storage.GetDb().Create(&organizations.Grant{
		ID: uuid.New(), TeamID: teamID, SiteID: "eu-" + uuid.NewString()[:8], Role: "ADMIN",
		CreatedAt: time.Now().UTC(),
	}).Error)
}

func teamMembers(t *testing.T, teamID uuid.UUID) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	require.NoError(t, storage.GetDb().Table("team_memberships").Where("team_id = ?", teamID).
		Pluck("user_id", &ids).Error)
	return ids
}

func auditCount(t *testing.T, pattern string) int {
	t.Helper()
	var count int64
	require.NoError(t, storage.GetDb().Table("audit_logs").Where("message LIKE ?", pattern).Count(&count).Error)
	return int(count)
}

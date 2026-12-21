package savedviews_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	projects_testing "obzly/internal/features/projects/testing"
	"obzly/internal/features/savedviews"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"
)

func Test_SavedViews_PrivateOrShared_OwnerOnlyChanges_AndADefaultPerKind(t *testing.T) {
	router := projects_testing.CreateTestRouter(savedviews.GetController())
	owner := "Bearer " + users_testing.CreateTestUser(users_enums.UserRoleMember).Token
	reader := "Bearer " + users_testing.CreateTestUser(users_enums.UserRoleMember).Token
	state := json.RawMessage(`{"range":"last6m","gran":"monthly","f":{"provider":["azure"]}}`)

	var shared, private savedviews.ViewDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/saved-views", owner,
		savedviews.ViewRequest{Kind: "cost", Name: "Azure spend by service", Shared: true, State: state},
		http.StatusOK, &shared)
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/saved-views", owner,
		savedviews.ViewRequest{Kind: "cost", Name: "Mine only", State: state}, http.StatusOK, &private)
	test_utils.MakePostRequest(t, router, "/api/v1/saved-views", owner,
		savedviews.ViewRequest{Kind: "cost", Name: "mine ONLY", State: state}, http.StatusBadRequest)
	test_utils.MakePostRequest(t, router, "/api/v1/saved-views", owner,
		savedviews.ViewRequest{Kind: "logs", Name: "Wrong kind", State: state}, http.StatusBadRequest)
	test_utils.MakePostRequest(t, router, "/api/v1/saved-views", owner,
		savedviews.ViewRequest{Kind: "cost", Name: "Not an object", State: json.RawMessage(`[1,2]`)},
		http.StatusBadRequest)

	var readerList savedviews.ViewList
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/saved-views?kind=cost", reader, http.StatusOK,
		&readerList)
	require.Len(t, readerList.Views, 1, "a private view stays private")
	assert.Equal(t, "Azure spend by service", readerList.Views[0].Name)
	assert.False(t, readerList.Views[0].Mine)
	assert.JSONEq(t, string(state), string(readerList.Views[0].State))

	test_utils.MakePutRequest(t, router, "/api/v1/saved-views/"+shared.ID.String(), reader,
		savedviews.ViewRequest{Name: "Taken over", State: state}, http.StatusForbidden)
	test_utils.MakeDeleteRequest(t, router, "/api/v1/saved-views/"+private.ID.String(), reader, http.StatusNotFound)

	test_utils.MakePutRequestAndUnmarshal(t, router, "/api/v1/saved-views/default", reader,
		savedviews.DefaultRequest{Kind: "cost", ViewID: &shared.ID}, http.StatusOK, &readerList)
	require.NotNil(t, readerList.DefaultID)
	assert.Equal(t, shared.ID, *readerList.DefaultID)
	test_utils.MakePutRequest(t, router, "/api/v1/saved-views/default", reader,
		savedviews.DefaultRequest{Kind: "cost", ViewID: &private.ID}, http.StatusNotFound)

	var renamed savedviews.ViewDTO
	test_utils.MakePutRequestAndUnmarshal(t, router, "/api/v1/saved-views/"+shared.ID.String(), owner,
		savedviews.ViewRequest{Name: "Azure by service", Shared: true, State: state}, http.StatusOK, &renamed)
	assert.Equal(t, "Azure by service", renamed.Name)
	test_utils.MakeDeleteRequest(t, router, "/api/v1/saved-views/"+shared.ID.String(), owner, http.StatusOK)
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/saved-views?kind=cost", reader, http.StatusOK,
		&readerList)
	assert.Empty(t, readerList.Views)
	assert.Nil(t, readerList.DefaultID, "a deleted view is no one's default")
}

// A shared view reaches its owner's organization only, not every user of the
// instance; a user in several organizations picks one.
func Test_SharedView_IsSeenOnlyInItsOrganization(t *testing.T) {
	router := projects_testing.CreateTestRouter(savedviews.GetController())
	db := storage.GetDb()
	newUser := func() (string, uuid.UUID) {
		user := users_testing.CreateTestUser(users_enums.UserRoleMember)
		return "Bearer " + user.Token, user.UserID
	}
	newOrg := func(name string, members ...uuid.UUID) uuid.UUID {
		id := uuid.New()
		require.NoError(t, db.Exec("INSERT INTO organizations (id, name, slug) VALUES (?, ?, ?)",
			id, name, "savedviews-"+id.String()).Error)
		t.Cleanup(func() { db.Exec("DELETE FROM organizations WHERE id = ?", id) })
		for _, member := range members {
			require.NoError(t, db.Exec(
				"INSERT INTO organization_memberships (org_id, user_id, role) VALUES (?, ?, 'ORG_MEMBER')",
				id, member).Error)
		}
		return id
	}
	owner, ownerID := newUser()
	colleague, colleagueID := newUser()
	outsider, outsiderID := newUser()
	noOrg, _ := newUser()
	contoso := newOrg("Contoso", ownerID, colleagueID)
	fabrikam := newOrg("Fabrikam", outsiderID, ownerID)
	state := json.RawMessage(`{"range":"last6m"}`)

	test_utils.MakePostRequest(t, router, "/api/v1/saved-views", owner,
		savedviews.ViewRequest{Kind: "posture", Name: "Which org?", Shared: true, State: state},
		http.StatusBadRequest)
	other := uuid.New()
	test_utils.MakePostRequest(t, router, "/api/v1/saved-views", owner,
		savedviews.ViewRequest{Kind: "posture", Name: "Not mine", Shared: true, State: state, OrgID: &other},
		http.StatusBadRequest)

	var view savedviews.ViewDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/saved-views", owner,
		savedviews.ViewRequest{Kind: "posture", Name: "Contoso findings", Shared: true, State: state, OrgID: &contoso},
		http.StatusOK, &view)
	require.NotNil(t, view.OrgID)
	assert.Equal(t, contoso, *view.OrgID)
	assert.Equal(t, "Contoso", view.OrgName)

	seen := func(token string) bool {
		var list savedviews.ViewList
		test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/saved-views?kind=posture", token, http.StatusOK, &list)
		for _, item := range list.Views {
			if item.ID == view.ID {
				return true
			}
		}
		return false
	}
	assert.True(t, seen(colleague))
	assert.False(t, seen(outsider), "another organization's member")
	assert.False(t, seen(noOrg), "a user in no organization counts as Default's")
	test_utils.MakePutRequest(t, router, "/api/v1/saved-views/default", outsider,
		savedviews.DefaultRequest{Kind: "posture", ViewID: &view.ID}, http.StatusNotFound)
	test_utils.MakePutRequest(t, router, "/api/v1/saved-views/"+view.ID.String(), outsider,
		savedviews.ViewRequest{Name: "Taken over", State: state}, http.StatusNotFound)

	// Moving it to Fabrikam swaps who sees it, and drops a default that no longer opens.
	test_utils.MakePutRequest(t, router, "/api/v1/saved-views/default", colleague,
		savedviews.DefaultRequest{Kind: "posture", ViewID: &view.ID}, http.StatusOK)
	test_utils.MakePutRequestAndUnmarshal(t, router, "/api/v1/saved-views/"+view.ID.String(), owner,
		savedviews.ViewRequest{Name: "Contoso findings", Shared: true, State: state, OrgID: &fabrikam},
		http.StatusOK, &view)
	assert.True(t, seen(outsider))
	assert.False(t, seen(colleague))
	var list savedviews.ViewList
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/saved-views?kind=posture", colleague, http.StatusOK, &list)
	assert.Nil(t, list.DefaultID)

	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/saved-views?kind=posture", owner, http.StatusOK, &list)
	require.Len(t, list.ShareOrgs, 2)
	assert.Equal(t, "Contoso", list.ShareOrgs[0].Name)
	test_utils.MakeDeleteRequest(t, router, "/api/v1/saved-views/"+view.ID.String(), owner, http.StatusOK)
}

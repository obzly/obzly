package audit_logs

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	user_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Following nextCursor walks every entry once, in order, entries with the
// same time included, and the last page has no cursor.
func Test_GetUserAuditLogs_FollowingNextCursor_ListsEveryEntryOnceInOrder(t *testing.T) {
	users_testing.CleanupPlans()
	user := users_testing.CreateTestUser(user_enums.UserRoleMember)
	router := createRouter()
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	var want []string
	for i := range 7 {
		// Pairs share a time, so only the id orders them.
		at := start.Add(time.Duration(i/2) * time.Minute)
		entry := &AuditLog{UserID: &user.UserID, Message: fmt.Sprintf("entry %d", i), CreatedAt: at}
		require.NoError(t, auditLogRepository.Create(entry))
	}
	var all []*AuditLogDTO
	require.NoError(t, storage.GetDb().Raw(`SELECT id, message, created_at FROM audit_logs WHERE user_id = ?
		ORDER BY created_at DESC, id DESC`, user.UserID).Scan(&all).Error)
	for _, entry := range all {
		want = append(want, entry.Message)
	}

	var got []string
	cursor, pages := "", 0
	for {
		url := fmt.Sprintf("/api/v1/audit-logs/users/%s?limit=3&cursor=%s", user.UserID, cursor)
		var page GetAuditLogsResponse
		test_utils.MakeGetRequestAndUnmarshal(t, router, url, "Bearer "+user.Token, http.StatusOK, &page)
		pages++
		assert.Equal(t, int64(7), page.Total)
		got = append(got, extractMessages(page.AuditLogs)...)
		if page.NextCursor == "" {
			break
		}
		require.Less(t, pages, 5)
		cursor = page.NextCursor
	}

	assert.Equal(t, 3, pages)
	assert.Equal(t, want, got)
	test_utils.MakeGetRequest(t, router, fmt.Sprintf("/api/v1/audit-logs/users/%s?cursor=nonsense", user.UserID),
		"Bearer "+user.Token, http.StatusBadRequest)
}

// The total stops at maxCount instead of counting every entry; totalCapped
// says there are more.
func Test_GetUserAuditLogs_MoreEntriesThanTheCountCap_ReportsACappedTotal(t *testing.T) {
	users_testing.CleanupPlans()
	user := users_testing.CreateTestUser(user_enums.UserRoleMember)
	router := createRouter()
	require.NoError(t, storage.GetDb().Exec(`INSERT INTO audit_logs (id, user_id, message, created_at)
		SELECT gen_random_uuid(), ?, 'bulk ' || n, now() - n * interval '1 second'
		FROM generate_series(1, ?) AS n`, user.UserID, maxCount+5).Error)
	t.Cleanup(func() { storage.GetDb().Where("user_id = ?", user.UserID).Delete(&AuditLog{}) })

	var page GetAuditLogsResponse
	test_utils.MakeGetRequestAndUnmarshal(t, router,
		fmt.Sprintf("/api/v1/audit-logs/users/%s?limit=10", user.UserID), "Bearer "+user.Token, http.StatusOK, &page)

	assert.Equal(t, int64(maxCount), page.Total)
	assert.True(t, page.TotalCapped)
	assert.Len(t, page.AuditLogs, 10)
	assert.NotEmpty(t, page.NextCursor)
}

// Entries other than MCP activity go after the audit retention; 0 keeps them.
func Test_DeleteExpiredAuditLogs_RemovesOnlyOldEntriesOtherThanMCP(t *testing.T) {
	now := time.Now().UTC()
	category := CategoryMCP
	oldOther := &AuditLog{Message: "old sign-in", CreatedAt: now.AddDate(0, 0, -400)}
	recentOther := &AuditLog{Message: "recent sign-in", CreatedAt: now.AddDate(0, 0, -300)}
	oldMCP := &AuditLog{Message: "old call", CreatedAt: now.AddDate(0, 0, -400), Category: &category}
	ids := []uuid.UUID{}
	for _, entry := range []*AuditLog{oldOther, recentOther, oldMCP} {
		require.NoError(t, auditLogRepository.Create(entry))
		ids = append(ids, entry.ID)
	}
	t.Cleanup(func() { storage.GetDb().Where("id IN ?", ids).Delete(&AuditLog{}) })
	left := func() []uuid.UUID {
		var found []uuid.UUID
		require.NoError(t, storage.GetDb().Model(&AuditLog{}).Where("id IN ?", ids).Pluck("id", &found).Error)
		return found
	}

	_, err := auditLogService.DeleteExpiredAuditLogs(context.Background(), now, 0)
	require.NoError(t, err)
	assert.Len(t, left(), 3, "0 keeps forever")

	_, err = auditLogService.DeleteExpiredAuditLogs(context.Background(), now, 365)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{recentOther.ID, oldMCP.ID}, left(),
		"MCP activity has its own retention")
}

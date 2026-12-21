package audit_logs

import (
	"fmt"
	"obzly/internal/storage"
	"strings"
	"time"

	"github.com/google/uuid"
)

type AuditLogRepository struct{}

func (r *AuditLogRepository) Create(auditLog *AuditLog) error {
	if auditLog.ID == uuid.Nil {
		auditLog.ID = uuid.New()
	}

	return storage.GetDb().Create(auditLog).Error
}

// RecentForOrg reads idx_audit_logs_org_id: at most limit rows.
func (r *AuditLogRepository) RecentForOrg(orgID uuid.UUID, limit int) ([]*AuditLog, error) {
	logs := []*AuditLog{}
	err := storage.GetDb().Where("org_id = ?", orgID).Order("created_at DESC").Limit(limit).Find(&logs).Error
	return logs, err
}

// AuditLogFilter narrows and orders the global, a project's or a user's audit log.
type AuditLogFilter struct {
	ProjectID  *uuid.UUID // nil = every project (the global log)
	UserID     *uuid.UUID // one user's entries
	BeforeDate *time.Time
	User       string // matches user name or email
	Action     string // matches the message
	SortBy     string // "createdAt" (default) or "user"
	SortOrder  string // "desc" (default) or "asc"
	Category   string // exact; "" = every entry
	TokenID    *uuid.UUID
	// After: the page starts after this entry (keyset paging, createdAt order only).
	After *AuditLogCursor
}

// AuditLogCursor is the last entry of a page, in created_at, id order.
type AuditLogCursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

// likePattern turns a search term into a case-insensitive substring pattern,
// escaping LIKE's own wildcards so they match literally.
func likePattern(term string) string {
	escaped := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(strings.TrimSpace(term))
	return "%" + escaped + "%"
}

func (f AuditLogFilter) where() (string, []any) {
	clauses := []string{}
	args := []any{}
	if f.ProjectID != nil {
		clauses = append(clauses, "al.project_id = ?")
		args = append(args, *f.ProjectID)
	}
	if f.UserID != nil {
		clauses = append(clauses, "al.user_id = ?")
		args = append(args, *f.UserID)
	}
	if f.BeforeDate != nil {
		clauses = append(clauses, "al.created_at < ?")
		args = append(args, *f.BeforeDate)
	}
	if strings.TrimSpace(f.User) != "" {
		clauses = append(clauses, `(u.name ILIKE ? ESCAPE '\' OR u.email ILIKE ? ESCAPE '\')`)
		args = append(args, likePattern(f.User), likePattern(f.User))
	}
	if f.Category != "" {
		clauses = append(clauses, "al.category = ?")
		args = append(args, f.Category)
	}
	if f.TokenID != nil {
		clauses = append(clauses, "al.token_id = ?")
		args = append(args, *f.TokenID)
	}
	if strings.TrimSpace(f.Action) != "" {
		clauses = append(clauses, `al.message ILIKE ? ESCAPE '\'`)
		args = append(args, likePattern(f.Action))
	}
	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// pageWhere is where() plus the keyset condition, which a count leaves out.
func (f AuditLogFilter) pageWhere() (string, []any) {
	where, args := f.where()
	if f.After == nil || f.SortBy == "user" {
		return where, args
	}
	condition := "(al.created_at, al.id) < (?, ?)"
	if f.ascending() {
		condition = "(al.created_at, al.id) > (?, ?)"
	}
	args = append(args, f.After.CreatedAt, f.After.ID)
	if where == "" {
		return " WHERE " + condition, args
	}
	return where + " AND " + condition, args
}

func (f AuditLogFilter) ascending() bool { return strings.EqualFold(f.SortOrder, "asc") }

// orderBy is built only from fixed strings, never from the request text. The
// id breaks ties, so keyset pages neither skip nor repeat entries.
func (f AuditLogFilter) orderBy() string {
	direction := "DESC"
	if f.ascending() {
		direction = "ASC"
	}
	if f.SortBy == "user" {
		// System entries (no user) sort after named users either way.
		return fmt.Sprintf(" ORDER BY COALESCE(u.name, u.email) %s NULLS LAST, al.created_at DESC, al.id DESC",
			direction)
	}
	return fmt.Sprintf(" ORDER BY al.created_at %s, al.id %s", direction, direction)
}

const globalAuditLogFrom = `
		FROM audit_logs al
		LEFT JOIN users u ON al.user_id = u.id
		LEFT JOIN projects p ON al.project_id = p.id`

// List reads one page: after filter.After when set (keyset), else at offset.
func (r *AuditLogRepository) List(limit, offset int, filter AuditLogFilter) ([]*AuditLogDTO, error) {
	var auditLogs = make([]*AuditLogDTO, 0)

	where, args := filter.pageWhere()
	sql := `
		SELECT
			al.id,
			al.user_id,
			al.project_id,
			al.message,
			al.created_at,
			u.email as user_email,
			u.name as user_name,
			p.name as project_name,
			al.token_id,
			al.category` + globalAuditLogFrom + where + filter.orderBy() + " LIMIT ? OFFSET ?"
	if filter.After != nil {
		offset = 0
	}
	args = append(args, limit, offset)

	err := storage.GetDb().Raw(sql, args...).Scan(&auditLogs).Error

	return auditLogs, err
}

// TokenActivity sums the user's MCP entries per token since a time, reading
// idx_audit_logs_token_id. The user_id condition keeps other users' entries out.
func (r *AuditLogRepository) TokenActivity(
	userID uuid.UUID, tokenIDs []uuid.UUID, since time.Time,
) ([]TokenActivity, error) {
	activity := []TokenActivity{}
	if len(tokenIDs) == 0 {
		return activity, nil
	}
	err := storage.GetDb().Raw(`
		SELECT token_id, COUNT(*) AS calls,
			COUNT(*) FILTER (WHERE details->>'outcome' <> 'ok') AS failed,
			MAX(created_at) AS last_call_at
		FROM audit_logs
		WHERE token_id IN ? AND user_id = ? AND created_at >= ?
		GROUP BY token_id`, tokenIDs, userID, since).Scan(&activity).Error
	return activity, err
}

// RecentTokenCalls is the user's newest MCP entries made with one token.
func (r *AuditLogRepository) RecentTokenCalls(userID, tokenID uuid.UUID, limit int) ([]*AuditLog, error) {
	logs := []*AuditLog{}
	err := storage.GetDb().Where("token_id = ? AND user_id = ?", tokenID, userID).
		Order("created_at DESC").Limit(limit).Find(&logs).Error
	return logs, err
}

// CountUpTo counts the entries matching filter, stopping past limit: a full
// count read the whole table for every page. capped says there are more.
func (r *AuditLogRepository) CountUpTo(filter AuditLogFilter, limit int) (count int64, capped bool, err error) {
	where, args := filter.where()
	from := " FROM audit_logs al"
	if strings.TrimSpace(filter.User) != "" {
		from += " LEFT JOIN users u ON al.user_id = u.id"
	}
	args = append(args, limit+1)
	err = storage.GetDb().Raw("SELECT count(*) FROM (SELECT 1"+from+where+" LIMIT ?) matched", args...).
		Scan(&count).Error
	if count > int64(limit) {
		return int64(limit), true, err
	}
	return count, false, err
}

// DeleteCategoryBefore deletes up to limit entries of category created
// before cutoff, so a large backlog goes in short transactions.
func (r *AuditLogRepository) DeleteCategoryBefore(category string, cutoff time.Time, limit int) (int64, error) {
	result := storage.GetDb().Exec(`DELETE FROM audit_logs WHERE id IN (
		SELECT id FROM audit_logs WHERE category = ? AND created_at < ? LIMIT ?)`, category, cutoff, limit)
	return result.RowsAffected, result.Error
}

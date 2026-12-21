package audit_logs

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	user_enums "obzly/internal/features/users/enums"
	user_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
)

// ErrInvalidTokenFilter: the tokenId filter is not a token id.
var ErrInvalidTokenFilter = errors.New("tokenId must be an access token or connected app id")

// ErrInvalidCursor: the cursor isn't one a page returned, or the sort is by user.
var ErrInvalidCursor = errors.New("cursor must be a nextCursor from the previous page, sorted by createdAt")

// maxCount caps a page's total: counting every matching entry read the whole
// table on each page.
const maxCount = 10000

type AuditLogService struct {
	auditLogRepository *AuditLogRepository
	logger             *slog.Logger
}

func (s *AuditLogService) WriteAuditLog(
	message string,
	userID *uuid.UUID,
	projectID *uuid.UUID,
) {
	auditLog := &AuditLog{
		UserID:    userID,
		ProjectID: projectID,
		Message:   message,
		CreatedAt: time.Now().UTC(),
	}

	err := s.auditLogRepository.Create(auditLog)
	if err != nil {
		s.logger.Error("failed to create audit log", "error", err)
		return
	}
}

// WriteMCPActivity records one MCP call made with tokenID (an access token or
// an OAuth grant), so the user and admins can list a token's activity.
func (s *AuditLogService) WriteMCPActivity(
	message string, userID uuid.UUID, tokenID *uuid.UUID, details MCPCallDetails,
) {
	encoded, _ := json.Marshal(details)
	text, category := string(encoded), CategoryMCP
	auditLog := &AuditLog{
		UserID: &userID, Message: message, CreatedAt: time.Now().UTC(), TokenID: tokenID, Category: &category,
		Details: &text,
	}
	if err := s.auditLogRepository.Create(auditLog); err != nil {
		s.logger.Error("failed to create audit log", "error", err)
	}
}

// TokenActivity is the user's MCP activity per token since a time (no
// permission check: it only reads the user's own entries).
func (s *AuditLogService) TokenActivity(
	userID uuid.UUID, tokenIDs []uuid.UUID, since time.Time,
) (map[uuid.UUID]TokenActivity, error) {
	rows, err := s.auditLogRepository.TokenActivity(userID, tokenIDs, since)
	if err != nil {
		return nil, err
	}
	activity := make(map[uuid.UUID]TokenActivity, len(rows))
	for _, row := range rows {
		activity[row.TokenID] = row
	}
	return activity, nil
}

// RecentTokenCalls is the user's newest MCP calls made with one token, newest first.
func (s *AuditLogService) RecentTokenCalls(userID, tokenID uuid.UUID, limit int) ([]TokenCall, error) {
	logs, err := s.auditLogRepository.RecentTokenCalls(userID, tokenID, limit)
	if err != nil {
		return nil, err
	}
	calls := make([]TokenCall, 0, len(logs))
	for _, log := range logs {
		call := TokenCall{CreatedAt: log.CreatedAt}
		if log.Details != nil {
			_ = json.Unmarshal([]byte(*log.Details), &call.MCPCallDetails)
		}
		calls = append(calls, call)
	}
	return calls, nil
}

// WriteOrgAuditLog records an action on an organization made by no signed-in
// user (SCIM provisioning), so RecentOrgAuditLogs can list it.
func (s *AuditLogService) WriteOrgAuditLog(message string, orgID uuid.UUID) {
	auditLog := &AuditLog{Message: message, OrgID: &orgID, CreatedAt: time.Now().UTC()}
	if err := s.auditLogRepository.Create(auditLog); err != nil {
		s.logger.Error("failed to create audit log", "error", err)
	}
}

// RecentOrgAuditLogs is an organization's newest entries, newest first (no
// permission check: callers check access to the organization).
func (s *AuditLogService) RecentOrgAuditLogs(orgID uuid.UUID, limit int) ([]*AuditLog, error) {
	return s.auditLogRepository.RecentForOrg(orgID, limit)
}

func (s *AuditLogService) CreateAuditLog(auditLog *AuditLog) error {
	return s.auditLogRepository.Create(auditLog)
}

func (s *AuditLogService) GetGlobalAuditLogs(
	user *user_models.User,
	request *GetAuditLogsRequest,
) (*GetAuditLogsResponse, error) {
	if user.Role != user_enums.UserRoleAdmin {
		return nil, errors.New("only administrators can view global audit logs")
	}

	filter := AuditLogFilter{
		BeforeDate: request.BeforeDate,
		User:       request.User,
		Action:     request.Action,
		SortBy:     request.SortBy,
		SortOrder:  request.SortOrder,
		Category:   request.Category,
	}
	if request.TokenID != "" {
		tokenID, err := uuid.Parse(request.TokenID)
		if err != nil {
			return nil, ErrInvalidTokenFilter
		}
		filter.TokenID = &tokenID
	}
	return s.page(request, filter)
}

func (s *AuditLogService) GetUserAuditLogs(
	targetUserID uuid.UUID,
	user *user_models.User,
	request *GetAuditLogsRequest,
) (*GetAuditLogsResponse, error) {
	// Users can view their own logs, ADMIN can view any user's logs
	if user.Role != user_enums.UserRoleAdmin && user.ID != targetUserID {
		return nil, errors.New("insufficient permissions to view user audit logs")
	}

	return s.page(request, AuditLogFilter{UserID: &targetUserID, BeforeDate: request.BeforeDate})
}

func (s *AuditLogService) GetProjectAuditLogs(
	projectID uuid.UUID,
	request *GetAuditLogsRequest,
) (*GetAuditLogsResponse, error) {
	return s.page(request, AuditLogFilter{
		ProjectID:  &projectID,
		BeforeDate: request.BeforeDate,
		User:       request.User,
		Action:     request.Action,
		SortBy:     request.SortBy,
		SortOrder:  request.SortOrder,
	})
}

// page reads one page of filter's entries: after request.Cursor (keyset)
// when given, else at request.Offset, with a count capped at maxCount.
func (s *AuditLogService) page(request *GetAuditLogsRequest, filter AuditLogFilter) (*GetAuditLogsResponse, error) {
	limit := request.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	offset := max(request.Offset, 0)
	if request.Cursor != "" {
		if filter.SortBy == "user" {
			return nil, ErrInvalidCursor
		}
		cursor, err := decodeCursor(request.Cursor)
		if err != nil {
			return nil, err
		}
		filter.After, offset = cursor, 0
	}

	// One entry more than the page says whether there is a next one.
	auditLogs, err := s.auditLogRepository.List(limit+1, offset, filter)
	if err != nil {
		return nil, err
	}
	more := len(auditLogs) > limit
	auditLogs = auditLogs[:min(len(auditLogs), limit)]
	// The full count, not the page length, or a full page looks like the last one.
	total, capped, err := s.auditLogRepository.CountUpTo(filter, maxCount)
	if err != nil {
		return nil, err
	}

	response := &GetAuditLogsResponse{
		AuditLogs:   auditLogs,
		Total:       total,
		TotalCapped: capped,
		Limit:       limit,
		Offset:      offset,
	}
	if more && filter.SortBy != "user" {
		last := auditLogs[len(auditLogs)-1]
		response.NextCursor = encodeCursor(AuditLogCursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	return response, nil
}

func encodeCursor(cursor AuditLogCursor) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(cursor.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + cursor.ID.String()))
}

func decodeCursor(text string) (*AuditLogCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		return nil, ErrInvalidCursor
	}
	at, id, ok := strings.Cut(string(raw), "|")
	if !ok {
		return nil, ErrInvalidCursor
	}
	createdAt, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return nil, ErrInvalidCursor
	}
	entryID, err := uuid.Parse(id)
	if err != nil {
		return nil, ErrInvalidCursor
	}
	return &AuditLogCursor{CreatedAt: createdAt, ID: entryID}, nil
}

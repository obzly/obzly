package audit_logs

import (
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	user_enums "obzly/internal/features/users/enums"
	user_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
)

// ErrInvalidTokenFilter: the tokenId filter is not a token id.
var ErrInvalidTokenFilter = errors.New("tokenId must be an access token or connected app id")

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

	limit := request.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}

	offset := max(request.Offset, 0)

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
	auditLogs, err := s.auditLogRepository.List(limit, offset, filter)
	if err != nil {
		return nil, err
	}

	total, err := s.auditLogRepository.Count(filter)
	if err != nil {
		return nil, err
	}

	return &GetAuditLogsResponse{
		AuditLogs: auditLogs,
		Total:     total,
		Limit:     limit,
		Offset:    offset,
	}, nil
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

	limit := request.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}

	offset := max(request.Offset, 0)

	auditLogs, err := s.auditLogRepository.GetByUser(targetUserID, limit, offset, request.BeforeDate)
	if err != nil {
		return nil, err
	}

	// The full count, not the page length, or a full page looks like the last one.
	total, err := s.auditLogRepository.CountByUser(targetUserID, request.BeforeDate)
	if err != nil {
		return nil, err
	}

	return &GetAuditLogsResponse{
		AuditLogs: auditLogs,
		Total:     total,
		Limit:     limit,
		Offset:    offset,
	}, nil
}

func (s *AuditLogService) GetProjectAuditLogs(
	projectID uuid.UUID,
	request *GetAuditLogsRequest,
) (*GetAuditLogsResponse, error) {
	limit := request.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}

	offset := max(request.Offset, 0)

	filter := AuditLogFilter{
		ProjectID:  &projectID,
		BeforeDate: request.BeforeDate,
		User:       request.User,
		Action:     request.Action,
		SortBy:     request.SortBy,
		SortOrder:  request.SortOrder,
	}
	auditLogs, err := s.auditLogRepository.List(limit, offset, filter)
	if err != nil {
		return nil, err
	}

	// Full count, as in GetUserAuditLogs.
	total, err := s.auditLogRepository.Count(filter)
	if err != nil {
		return nil, err
	}

	return &GetAuditLogsResponse{
		AuditLogs: auditLogs,
		Total:     total,
		Limit:     limit,
		Offset:    offset,
	}, nil
}

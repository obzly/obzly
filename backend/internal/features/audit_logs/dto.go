package audit_logs

import (
	"time"

	"github.com/google/uuid"
)

type GetAuditLogsRequest struct {
	Limit      int        `form:"limit"      json:"limit"`
	Offset     int        `form:"offset"     json:"offset"`
	BeforeDate *time.Time `form:"beforeDate" json:"beforeDate"`

	// Global and project logs: case-insensitive substring filters, and sorting.
	User      string `form:"user"      json:"user"`      // user name or email
	Action    string `form:"action"    json:"action"`    // the log message
	SortBy    string `form:"sortBy"    json:"sortBy"`    // createdAt (default) or user
	SortOrder string `form:"sortOrder" json:"sortOrder"` // desc (default) or asc
	// Global log only: "mcp" for MCP activity; tokenId for one token's or OAuth grant's.
	Category string `form:"category" json:"category"`
	TokenID  string `form:"tokenId"  json:"tokenId"`
}

type GetAuditLogsResponse struct {
	AuditLogs []*AuditLogDTO `json:"auditLogs"`
	Total     int64          `json:"total"`
	Limit     int            `json:"limit"`
	Offset    int            `json:"offset"`
}

type AuditLogDTO struct {
	ID          uuid.UUID  `json:"id"          gorm:"column:id"`
	UserID      *uuid.UUID `json:"userId"      gorm:"column:user_id"`
	ProjectID   *uuid.UUID `json:"projectId"   gorm:"column:project_id"`
	Message     string     `json:"message"     gorm:"column:message"`
	CreatedAt   time.Time  `json:"createdAt"   gorm:"column:created_at"`
	UserEmail   *string    `json:"userEmail"   gorm:"column:user_email"`
	UserName    *string    `json:"userName"    gorm:"column:user_name"`
	ProjectName *string    `json:"projectName" gorm:"column:project_name"`
	TokenID     *uuid.UUID `json:"tokenId"     gorm:"column:token_id"`
	Category    *string    `json:"category"    gorm:"column:category"`
}

// TokenActivity sums one token's MCP calls over a period.
type TokenActivity struct {
	TokenID    uuid.UUID `json:"-"          gorm:"column:token_id"`
	Calls      int64     `json:"calls"      gorm:"column:calls"`
	Failed     int64     `json:"failed"     gorm:"column:failed"`
	LastCallAt time.Time `json:"lastCallAt" gorm:"column:last_call_at"`
}

// TokenCall is one MCP call in a token's recent activity.
type TokenCall struct {
	CreatedAt time.Time `json:"createdAt"`
	MCPCallDetails
}

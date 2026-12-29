package audit_logs

import (
	"time"

	"github.com/google/uuid"
)

type AuditLog struct {
	ID        uuid.UUID  `json:"id"        gorm:"column:id"`
	UserID    *uuid.UUID `json:"userId"    gorm:"column:user_id"`
	ProjectID *uuid.UUID `json:"projectId" gorm:"column:project_id"`
	Message   string     `json:"message"   gorm:"column:message"`
	CreatedAt time.Time  `json:"createdAt" gorm:"column:created_at"`
	// OrgID: the organization the entry is about (SCIM provisioning).
	OrgID *uuid.UUID `json:"orgId,omitempty" gorm:"column:org_id"`
	// TokenID: the access token or OAuth grant an MCP call was made with.
	TokenID  *uuid.UUID `json:"tokenId,omitempty"  gorm:"column:token_id"`
	Category *string    `json:"category,omitempty" gorm:"column:category"`
	// Details: JSON, an MCPCallDetails for MCP entries.
	Details *string `json:"-" gorm:"column:details"`
}

// CategoryMCP marks entries for MCP tool calls, resource reads and writes.
const CategoryMCP = "mcp"

// MCPCallDetails is what an MCP entry records beyond its message.
type MCPCallDetails struct {
	Kind    string `json:"kind"` // tool, resource or write
	Name    string `json:"name"`
	Site    string `json:"site,omitempty"`
	Project string `json:"project,omitempty"`
	Outcome string `json:"outcome"` // ok, failed or refused
	Status  int    `json:"status,omitempty"`
	Bytes   int    `json:"bytes,omitempty"`
	// DurationMs, Client (the MCP client's own name, e.g. claude-code, or the
	// start of its User-Agent) and Failure are recorded since v1.3.4; older
	// entries lack them. Failure is
	// canceled, timeout, site_<status> or a kind in mcp/calls.go; older
	// entries say refused for most of those kinds.
	DurationMs int64  `json:"durationMs,omitempty"`
	Client     string `json:"client,omitempty"`
	Failure    string `json:"failure,omitempty"`
}

func (AuditLog) TableName() string {
	return "audit_logs"
}

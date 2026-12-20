package audit_logs

import (
	"errors"
	"fmt"
	"time"

	user_enums "obzly/internal/features/users/enums"
	user_models "obzly/internal/features/users/models"
	"obzly/internal/storage"

	"github.com/google/uuid"
)

const (
	maxMCPUsageRange = 92 * 24 * time.Hour
	maxMCPUsageRows  = 50
)

var ErrInvalidMCPUsageRequest = errors.New("invalid MCP usage request")

type MCPUsageRequest struct {
	From time.Time `form:"from" time_format:"2006-01-02T15:04:05Z07:00"`
	To   time.Time `form:"to"   time_format:"2006-01-02T15:04:05Z07:00"`
	// All: every user's calls (administrators only); otherwise the caller's own.
	All bool `form:"all"`
}

type MCPUsageSummaryDTO struct {
	Calls   int64 `json:"calls"`
	Users   int64 `json:"users"`
	Tokens  int64 `json:"tokens"`
	Failed  int64 `json:"failed"`
	Refused int64 `json:"refused"`
	Bytes   int64 `json:"bytes"`
	// Durations are known for calls recorded since v1.3.4 only.
	P50Ms float64 `json:"p50Ms"`
	P95Ms float64 `json:"p95Ms"`
}

type MCPUsagePointDTO struct {
	// Bucket start, Unix milliseconds.
	Bucket int64 `json:"bucket"`
	Calls  int64 `json:"calls"`
	Failed int64 `json:"failed"`
}

type MCPUsageRowDTO struct {
	Key      string  `json:"key"`
	Calls    int64   `json:"calls"`
	Failed   int64   `json:"failed"`
	Refused  int64   `json:"refused"`
	Users    int64   `json:"users"`
	P95Ms    float64 `json:"p95Ms"`
	Bytes    int64   `json:"bytes"`
	LastSeen int64   `json:"lastSeen"`
}

type MCPUsageResponseDTO struct {
	Summary       MCPUsageSummaryDTO `json:"summary"`
	Timeseries    []MCPUsagePointDTO `json:"timeseries"`
	BucketSeconds int64              `json:"bucketSeconds"`
	Tools         []MCPUsageRowDTO   `json:"tools"`
	Users         []MCPUsageRowDTO   `json:"users"`
	Clients       []MCPUsageRowDTO   `json:"clients"`
	Projects      []MCPUsageRowDTO   `json:"projects"`
	// Failures: Key is the failure kind (timeout, site_502, ...) or the outcome
	// for entries older than v1.3.4.
	Failures []MCPUsageRowDTO `json:"failures"`
	// All: the response covers every user's calls.
	All bool `json:"all"`
}

// GetMCPUsage sums MCP calls (tool calls, resource reads, writes) from the
// audit log: the caller's own, or everyone's for an administrator asking for
// all. Read through idx_audit_logs_category.
func (s *AuditLogService) GetMCPUsage(user *user_models.User, request *MCPUsageRequest) (*MCPUsageResponseDTO, error) {
	if request.All && user.Role != user_enums.UserRoleAdmin {
		return nil, errors.New("only administrators can view everyone's MCP usage")
	}
	if request.To.IsZero() {
		request.To = time.Now().UTC()
	}
	if request.From.IsZero() {
		request.From = request.To.Add(-7 * 24 * time.Hour)
	}
	if !request.From.Before(request.To) || request.To.Sub(request.From) > maxMCPUsageRange {
		return nil, fmt.Errorf("%w: from must be before to, at most 92 days apart", ErrInvalidMCPUsageRequest)
	}

	var onlyUser *uuid.UUID
	if !request.All {
		onlyUser = &user.ID
	}
	bucket := mcpUsageBucket(request.To.Sub(request.From))
	return s.auditLogRepository.MCPUsage(request.From.UTC(), request.To.UTC(), onlyUser, bucket, request.All)
}

// MCPUsage runs the usage aggregates over the MCP entries in [from, to).
func (r *AuditLogRepository) MCPUsage(
	from, to time.Time, onlyUser *uuid.UUID, bucket time.Duration, all bool,
) (*MCPUsageResponseDTO, error) {
	where := `al.category = 'mcp' AND al.created_at >= ? AND al.created_at < ?`
	args := []any{from, to}
	if onlyUser != nil {
		where += ` AND al.user_id = ?`
		args = append(args, *onlyUser)
	}
	base := `WITH c AS (
	SELECT al.created_at, al.user_id, al.token_id,
		COALESCE(u.email, '') AS email,
		COALESCE(al.details->>'kind', '') AS kind,
		COALESCE(al.details->>'name', '') AS name,
		COALESCE(al.details->>'outcome', 'ok') AS outcome,
		COALESCE(NULLIF(al.details->>'failure', ''), al.details->>'outcome', '') AS failure,
		COALESCE(al.details->>'client', '') AS client,
		COALESCE(al.details->>'project', '') AS project,
		COALESCE(al.details->>'site', '') AS site,
		COALESCE((al.details->>'bytes')::BIGINT, 0) AS bytes,
		(al.details->>'durationMs')::DOUBLE PRECISION AS duration_ms
	FROM audit_logs al LEFT JOIN users u ON al.user_id = u.id
	WHERE ` + where + `
)
`
	db := storage.GetDb()
	response := &MCPUsageResponseDTO{
		BucketSeconds: int64(bucket / time.Second), All: all,
		Timeseries: []MCPUsagePointDTO{}, Tools: []MCPUsageRowDTO{}, Users: []MCPUsageRowDTO{},
		Clients: []MCPUsageRowDTO{}, Projects: []MCPUsageRowDTO{}, Failures: []MCPUsageRowDTO{},
	}

	if err := db.Raw(base+`SELECT
	count(*) AS calls,
	count(DISTINCT user_id) AS users,
	count(DISTINCT token_id) AS tokens,
	count(*) FILTER (WHERE outcome = 'failed') AS failed,
	count(*) FILTER (WHERE outcome = 'refused') AS refused,
	COALESCE(sum(bytes), 0) AS bytes,
	COALESCE(percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms), 0) AS p50_ms,
	COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms), 0) AS p95_ms
FROM c`, args...).Scan(&response.Summary).Error; err != nil {
		return nil, fmt.Errorf("failed to sum MCP usage: %w", err)
	}

	points := []struct {
		Bucket time.Time
		Calls  int64
		Failed int64
	}{}
	if err := db.Raw(base+`SELECT
	to_timestamp(floor(extract(epoch FROM created_at) / ?) * ?) AS bucket,
	count(*) AS calls,
	count(*) FILTER (WHERE outcome = 'failed') AS failed
FROM c GROUP BY 1 ORDER BY 1`, append(append([]any{}, args...), bucket.Seconds(), bucket.Seconds())...).
		Scan(&points).Error; err != nil {
		return nil, fmt.Errorf("failed to bucket MCP usage: %w", err)
	}
	for _, point := range points {
		response.Timeseries = append(response.Timeseries, MCPUsagePointDTO{
			Bucket: point.Bucket.UnixMilli(), Calls: point.Calls, Failed: point.Failed,
		})
	}

	for _, breakdown := range []struct {
		key    string
		where  string
		target *[]MCPUsageRowDTO
	}{
		{"name", "true", &response.Tools},
		{"email", "email <> ''", &response.Users},
		{"client", "client <> ''", &response.Clients},
		{"CASE WHEN site <> '' THEN site || ' / ' || project ELSE project END", "project <> ''", &response.Projects},
		{"failure", "outcome <> 'ok'", &response.Failures},
	} {
		rows, err := r.mcpUsageRows(base, args, breakdown.key, breakdown.where)
		if err != nil {
			return nil, err
		}
		*breakdown.target = rows
	}
	return response, nil
}

// mcpUsageRows groups the entries by key (a fixed expression, never input).
func (r *AuditLogRepository) mcpUsageRows(base string, args []any, key, where string) ([]MCPUsageRowDTO, error) {
	rows := []struct {
		Key      string
		Calls    int64
		Failed   int64
		Refused  int64
		Users    int64
		P95Ms    float64
		Bytes    int64
		LastSeen time.Time
	}{}
	if err := storage.GetDb().Raw(base+`SELECT
	`+key+` AS key,
	count(*) AS calls,
	count(*) FILTER (WHERE outcome = 'failed') AS failed,
	count(*) FILTER (WHERE outcome = 'refused') AS refused,
	count(DISTINCT user_id) AS users,
	COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms), 0) AS p95_ms,
	COALESCE(sum(bytes), 0) AS bytes,
	max(created_at) AS last_seen
FROM c WHERE `+where+`
GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT `+fmt.Sprint(maxMCPUsageRows), args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to group MCP usage: %w", err)
	}
	result := make([]MCPUsageRowDTO, 0, len(rows))
	for _, row := range rows {
		result = append(result, MCPUsageRowDTO{
			Key: row.Key, Calls: row.Calls, Failed: row.Failed, Refused: row.Refused, Users: row.Users,
			P95Ms: row.P95Ms, Bytes: row.Bytes, LastSeen: row.LastSeen.UnixMilli(),
		})
	}
	return result, nil
}

// mcpUsageBucket keeps a range near 60 buckets: an hour up to 3 days, else a day.
func mcpUsageBucket(span time.Duration) time.Duration {
	if span <= 3*24*time.Hour {
		return time.Hour
	}
	return 24 * time.Hour
}

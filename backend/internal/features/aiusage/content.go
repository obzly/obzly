package aiusage

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"obzly/internal/features/aicontent"
	logs_core "obzly/internal/features/logs/core"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
)

const (
	maxContentItems   = 200
	maxContentRange   = 31 * 24 * time.Hour
	evaluationPrefix  = "gen_ai.evaluation."
	maxEvaluationRows = 50
	maxEvaluationTops = 5
)

var traceIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{1,64}$`)

// ContentItemDTO is one call's kept prompt and response (or a coding
// agent event's), shown to project owners and admins only.
type ContentItemDTO struct {
	Timestamp int64  `json:"timestamp"`
	TraceID   string `json:"traceId"`
	SpanID    string `json:"spanId"`
	Source    string `json:"source"`
	EventName string `json:"eventName"`
	Service   string `json:"service"`
	Operation string `json:"operation"`
	Model     string `json:"model"`
	Agent     string `json:"agent"`
	Redacted  bool   `json:"redacted"`
	// Fields: content field (aicontent.ContentFields) to its text.
	Fields map[string]string `json:"fields"`
}

type ContentResponseDTO struct {
	Items []ContentItemDTO `json:"items"`
}

type EvaluationLabelDTO struct {
	Label string `json:"label"`
	Count int64  `json:"count"`
}

// EvaluationRowDTO is one evaluation (gen_ai.evaluation.name) over the range.
type EvaluationRowDTO struct {
	Name    string `json:"name"`
	Results int64  `json:"results"`
	Scored  int64  `json:"scored"`
	// Average, Min and Max of gen_ai.evaluation.score.value (when scored).
	Average float64              `json:"average"`
	Min     float64              `json:"min"`
	Max     float64              `json:"max"`
	Errors  int64                `json:"errors"`
	Labels  []EvaluationLabelDTO `json:"labels"`
	Last    int64                `json:"last"`
}

type EvaluationsResponseDTO struct {
	Evaluations []EvaluationRowDTO `json:"evaluations"`
}

func (s *AIUsageService) GetAISettings(projectID uuid.UUID) (*aicontent.Settings, error) {
	settings, err := aicontent.Get(projectID)
	if err != nil {
		return nil, err
	}
	return &settings, nil
}

func (s *AIUsageService) SaveAISettings(
	projectID uuid.UUID, request aicontent.SettingsRequest, userID uuid.UUID,
) (*aicontent.Settings, error) {
	settings, err := aicontent.Save(projectID, request, userID)
	if errors.Is(err, aicontent.ErrInvalidSettings) {
		return nil, fmt.Errorf("%w: %s", ErrInvalidRequest, err.Error())
	}
	if err != nil {
		return nil, err
	}
	capture := "off"
	if settings.CaptureContent {
		capture = fmt.Sprintf("on (%d%% of calls, %d days, redaction %v)", settings.ContentSamplePercent,
			settings.ContentRetentionDays, onOff(settings.RedactContent))
	}
	s.audit.WriteAuditLog(fmt.Sprintf("AI settings changed: prompt and response capture %s, customer attribute %q, "+
		"feature attribute %q", capture, settings.CustomerAttribute, settings.FeatureAttribute), &userID, &projectID)
	return settings, nil
}

func (s *AIUsageService) DeleteAIContent(projectID, userID uuid.UUID) error {
	if err := aicontent.DeleteContent(projectID); err != nil {
		return err
	}
	s.audit.WriteAuditLog("AI content deleted: every kept prompt and response", &userID, &projectID)
	return nil
}

// GetAIContent is a trace's kept prompts and responses. Reading them is
// audited: they can hold what users typed.
func (s *AIUsageService) GetAIContent(
	projectID uuid.UUID, traceID string, from, to time.Time, userID uuid.UUID,
) (*ContentResponseDTO, error) {
	if !traceIDPattern.MatchString(traceID) {
		return nil, fmt.Errorf("%w: traceId must be a hex trace id", ErrInvalidRequest)
	}
	if from.IsZero() || to.IsZero() || !from.Before(to) || to.Sub(from) > maxContentRange {
		return nil, fmt.Errorf("%w: from and to are required, at most 31 days apart", ErrInvalidRequest)
	}
	repository, ok := logs_core.LookupAIContentRepository()
	if !ok {
		return &ContentResponseDTO{Items: []ContentItemDTO{}}, nil
	}
	f := func(field string) string { return "coalesce(json_extract_string(fields, '$." + field + "'), '')" }
	columns := ""
	for _, field := range aicontent.ContentFields {
		columns += ",\n\t" + f(field)
	}
	results, err := repository.ExecuteScopedSQL(projectID, &logs_core.ScopedSQLRequestDTO{
		From: from, To: to, MessagePrefix: "gen_ai.content", ScanBudget: s.scanBudget(),
		Statements: []logs_core.ScopedSQLStatement{{
			SQL: `SELECT epoch_ms(timestamp::TIMESTAMP)::BIGINT, coalesce(trace_id, ''), coalesce(span_id, ''),
	` + f("source") + `, ` + f("event_name") + `, ` + f("service_name") + `, ` + f("gen_ai_operation_name") + `,
	coalesce(nullif(` + f("gen_ai_request_model") + `, ''), ` + f("model") + `), ` + f("gen_ai_agent_name") + `,
	` + f("redacted") + columns + `
FROM logs WHERE lower(trace_id) = lower(?) ORDER BY timestamp LIMIT ` + fmt.Sprint(maxContentItems),
			Args: []any{traceID},
		}},
	})
	if err != nil {
		return nil, err
	}
	response := &ContentResponseDTO{Items: []ContentItemDTO{}}
	for _, r := range results[0].Rows {
		item := ContentItemDTO{
			Timestamp: toInt(r[0]), TraceID: toString(r[1]), SpanID: toString(r[2]), Source: toString(r[3]),
			EventName: toString(r[4]), Service: toString(r[5]), Operation: toString(r[6]), Model: toString(r[7]),
			Agent: toString(r[8]), Redacted: toString(r[9]) == "true", Fields: map[string]string{},
		}
		for i, field := range aicontent.ContentFields {
			if text := toString(r[10+i]); text != "" {
				item.Fields[field] = text
			}
		}
		response.Items = append(response.Items, item)
	}
	s.audit.WriteAuditLog(fmt.Sprintf("AI content viewed: trace %s (%d items)", traceID, len(response.Items)),
		&userID, &projectID)
	return response, nil
}

// GetEvaluations summarizes gen_ai.evaluation.result events: scores and
// labels per evaluation name.
func (s *AIUsageService) GetEvaluations(
	projectID uuid.UUID, filter *UsageFilter, user *users_models.User,
) (*EvaluationsResponseDTO, error) {
	if err := s.authorize(projectID, user, filter); err != nil {
		return nil, err
	}
	results, err := logs_core.GetAIRepository().ExecuteScopedSQL(projectID, &logs_core.ScopedSQLRequestDTO{
		From: filter.From, To: filter.To, MessagePrefix: evaluationPrefix, ScanBudget: s.scanBudget(),
		Statements: []logs_core.ScopedSQLStatement{{SQL: `WITH e AS (
	SELECT timestamp AS ts, fields::JSON AS f FROM logs
),
v AS (
	SELECT ts, coalesce(` + str("gen_ai_evaluation_name") + `, '') AS name,
		` + num("gen_ai_evaluation_score_value") + ` AS score,
		coalesce(` + str("gen_ai_evaluation_score_label") + `, '') AS label,
		` + str("error_type") + ` IS NOT NULL AS failed
	FROM e
)
SELECT 'name', name, '', count(*), count(score), coalesce(avg(score), 0), coalesce(min(score), 0),
	coalesce(max(score), 0), count(*) FILTER (WHERE failed), epoch_ms(max(ts)::TIMESTAMP)::BIGINT
FROM v GROUP BY name
UNION ALL
SELECT 'label', name, label, count(*), 0, 0, 0, 0, 0, 0 FROM v WHERE label <> '' GROUP BY name, label`}},
	})
	if err != nil {
		return nil, err
	}
	rows := map[string]*EvaluationRowDTO{}
	labels := map[string][]EvaluationLabelDTO{}
	for _, r := range results[0].Rows {
		name := toString(r[1])
		if toString(r[0]) == "label" {
			labels[name] = append(labels[name], EvaluationLabelDTO{Label: toString(r[2]), Count: toInt(r[3])})
			continue
		}
		rows[name] = &EvaluationRowDTO{
			Name: name, Results: toInt(r[3]), Scored: toInt(r[4]), Average: toFloat(r[5]), Min: toFloat(r[6]),
			Max: toFloat(r[7]), Errors: toInt(r[8]), Last: toInt(r[9]), Labels: []EvaluationLabelDTO{},
		}
	}
	response := &EvaluationsResponseDTO{Evaluations: []EvaluationRowDTO{}}
	for name, row := range rows {
		top := labels[name]
		sort.Slice(top, func(i, j int) bool {
			if top[i].Count != top[j].Count {
				return top[i].Count > top[j].Count
			}
			return top[i].Label < top[j].Label
		})
		if len(top) > maxEvaluationTops {
			top = top[:maxEvaluationTops]
		}
		if top != nil {
			row.Labels = top
		}
		response.Evaluations = append(response.Evaluations, *row)
	}
	sort.Slice(response.Evaluations, func(i, j int) bool {
		if response.Evaluations[i].Results != response.Evaluations[j].Results {
			return response.Evaluations[i].Results > response.Evaluations[j].Results
		}
		return response.Evaluations[i].Name < response.Evaluations[j].Name
	})
	if len(response.Evaluations) > maxEvaluationRows {
		response.Evaluations = response.Evaluations[:maxEvaluationRows]
	}
	return response, nil
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

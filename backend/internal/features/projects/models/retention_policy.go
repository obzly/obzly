package projects_models

import (
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"obzly/internal/features/orgplan"

	"github.com/google/uuid"
)

// Signals a retention policy applies to.
const (
	SignalLogs    = "logs"
	SignalTraces  = "traces"
	SignalMetrics = "metrics"
)

var Signals = []string{SignalLogs, SignalTraces, SignalMetrics}

// RetentionPolicy is one signal's retention and sampling for a project. Zero values
// mean the defaults: the project's log retention, no rollup-only aging, keep everything.
type RetentionPolicy struct {
	ProjectID uuid.UUID `json:"projectId" gorm:"column:project_id;primaryKey"`
	Signal    string    `json:"signal"    gorm:"column:signal;primaryKey"`
	// RetentionDays: how long raw data is kept; 0 = the project's log
	// retention (MaxLogsLifeDays). A plan's retention caps it.
	RetentionDays int `json:"retentionDays" gorm:"column:retention_days"`
	// RollupDays (metrics): keep the 5 m / 1 h rollups this long when it is
	// longer than RetentionDays; 0 = delete them with the samples.
	RollupDays int `json:"rollupDays" gorm:"column:rollup_days"`
	// SampleRate (traces): the share of traces kept besides error and slow
	// ones, decided per trace when a day's spans are compacted; 1 = all.
	SampleRate float64 `json:"sampleRate" gorm:"column:sample_rate"`
	// SlowMs (traces): a trace with a span at least this long is always
	// kept; 0 = no slow rule.
	SlowMs int `json:"slowMs" gorm:"column:slow_ms"`
	// SampleRules (logs): head sampling at ingest, first match wins.
	SampleRules LogSampleRules `json:"sampleRules" gorm:"column:sample_rules"`
	UpdatedAt   time.Time      `json:"updatedAt"   gorm:"column:updated_at"`
	// SampleStats: what the logs rules removed lately; only read, and null for
	// the other signals or when it couldn't be read.
	SampleStats []LogSampleStats `json:"sampleStats" gorm:"-"`
}

func (RetentionPolicy) TableName() string {
	return "retention_policies"
}

// LogSampleRule keeps Rate of the logs of Service (any if empty) at Level
// (any if empty) with message pattern Pattern (any if empty).
type LogSampleRule struct {
	// Service: a service_name, or the source of logs without one
	// (logs_core.SourceField: "k8s_workload=<name>", "(no service)").
	Service string `json:"service"`
	Level   string `json:"level"`
	// Pattern: a message pattern's pattern_hash; PatternText its template,
	// only shown in settings.
	Pattern     string  `json:"pattern,omitempty"`
	PatternText string  `json:"patternText,omitempty"`
	Rate        float64 `json:"rate"`
}

// LogSampleStats is what the rule for Service, Level and Pattern did in the
// last 24 hours.
type LogSampleStats struct {
	Service string `json:"service"`
	Level   string `json:"level"`
	Pattern string `json:"pattern,omitempty"`
	// Matched: lines the rule applied to; Removed: those it dropped.
	Matched int64 `json:"matched"`
	Removed int64 `json:"removed"`
	// OlderPattern: some matched by an earlier pattern version's hash, whose
	// pattern can be wider than the one it is called now.
	OlderPattern  bool      `json:"olderPattern"`
	LastMatchedAt time.Time `json:"lastMatchedAt"`
}

const (
	maxPatternHashLength = 64
	maxPatternTextLength = 500
)

type LogSampleRules []LogSampleRule

func (r LogSampleRules) Value() (driver.Value, error) {
	if r == nil {
		r = LogSampleRules{}
	}
	encoded, err := json.Marshal(r)
	return string(encoded), err
}

func (r *LogSampleRules) Scan(value any) error {
	switch v := value.(type) {
	case nil:
		*r = LogSampleRules{}
		return nil
	case []byte:
		return json.Unmarshal(v, r)
	case string:
		return json.Unmarshal([]byte(v), r)
	default:
		return fmt.Errorf("unexpected sample_rules type %T", value)
	}
}

// DefaultRetentionPolicy is signal's policy before anyone sets one.
func DefaultRetentionPolicy(projectID uuid.UUID, signal string) RetentionPolicy {
	return RetentionPolicy{ProjectID: projectID, Signal: signal, SampleRate: 1, SampleRules: LogSampleRules{}}
}

// Validate checks a policy as a user sent it.
func (p *RetentionPolicy) Validate() error {
	switch {
	case p.Signal != SignalLogs && p.Signal != SignalTraces && p.Signal != SignalMetrics:
		return fmt.Errorf("unknown signal %q", p.Signal)
	case p.RetentionDays < 0 || p.RollupDays < 0 || p.SlowMs < 0:
		return errors.New("days and thresholds can't be negative")
	case p.RetentionDays > 3650 || p.RollupDays > 3650:
		return errors.New("retention is at most 3650 days")
	case p.SampleRate < 0 || p.SampleRate > 1:
		return errors.New("sample rate must be between 0 and 1")
	case p.RollupDays > 0 && p.Signal != SignalMetrics:
		return errors.New("rollup retention applies to metrics only")
	case (p.SampleRate != 1 || p.SlowMs > 0) && p.Signal != SignalTraces:
		return errors.New("trace sampling applies to traces only")
	case len(p.SampleRules) > 0 && p.Signal != SignalLogs:
		return errors.New("sampling rules apply to logs only")
	case len(p.SampleRules) > 50:
		return errors.New("at most 50 sampling rules")
	}
	for _, rule := range p.SampleRules {
		if rule.Rate < 0 || rule.Rate > 1 {
			return errors.New("a rule's rate must be between 0 and 1")
		}
		if len(rule.Pattern) > maxPatternHashLength || strings.Trim(rule.Pattern, "0123456789abcdef") != "" {
			return errors.New("a rule's pattern must be a pattern hash")
		}
		if utf8.RuneCountInString(rule.PatternText) > maxPatternTextLength {
			return errors.New("a rule's pattern text is at most 500 characters")
		}
	}
	return nil
}

// EffectiveRetentionDays is how long signal's raw data is kept: the
// policy's days, else the project's log retention, capped by the owner's
// plan and the organization's.
func (p *Project) EffectiveRetentionDays(policy RetentionPolicy) int {
	days := policy.RetentionDays
	if days == 0 {
		days = p.MaxLogsLifeDays
	}
	if p.Plan != nil {
		days = orgplan.Stricter(days, p.Plan.MaxLogsLifeDays)
	}
	return orgplan.Stricter(days, orgplan.Current().MaxLogsLifeDays)
}

// Key identifies the logs a rule is for, whatever its rate, for the counts of
// what it dropped.
func (r LogSampleRule) Key() string {
	sum := sha256.Sum256([]byte(r.Service + "\x1f" + strings.ToLower(r.Level) + "\x1f" + r.Pattern))
	return hex.EncodeToString(sum[:8])
}

// SampledLog is a log as the sampling rules see it. The functions are only
// called when a rule needs them.
type SampledLog struct {
	Service, Level string
	// IsSource: a log whose Service is empty has this source.
	IsSource func(source string) bool
	// PatternHashes is the log's pattern_hash under each pattern version,
	// newest first, so a rule made before a version regrouped its pattern
	// still matches.
	PatternHashes func() []string
}

// Match is the first rule matching log, -1 for none, and whether only an
// earlier pattern version's hash matched it. Levels match case-insensitively.
func (r LogSampleRules) Match(log SampledLog) (index int, olderPattern bool) {
	var hashes []string
	hashed := false
	for i, rule := range r {
		if rule.Level != "" && !strings.EqualFold(rule.Level, log.Level) {
			continue
		}
		if rule.Service != "" && rule.Service != log.Service && (log.Service != "" || !log.IsSource(rule.Service)) {
			continue
		}
		if rule.Pattern == "" {
			return i, false
		}
		if !hashed {
			hashes, hashed = log.PatternHashes(), true
		}
		if at := slices.Index(hashes, rule.Pattern); at >= 0 {
			return i, at > 0
		}
	}
	return -1, false
}

// Dropping reports whether a rule can drop anything.
func (r LogSampleRules) Dropping() bool {
	return slices.ContainsFunc(r, func(rule LogSampleRule) bool { return rule.Rate < 1 })
}

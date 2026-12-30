package logs_core

import (
	"strings"
	"time"
)

// Several group fields in AggregationRequestDTO.GroupField are joined by
// GroupFieldsSeparator; each group key then holds their values joined by
// GroupKeySeparator (a value never contains it: it is a control character).
const (
	GroupFieldsSeparator = ","
	GroupKeySeparator    = "\x1f"
)

// Health map groupings (HealthMapRequestDTO.GroupBy).
const (
	HealthMapByKubernetes = "k8s"
	HealthMapByHost       = "host"
	HealthMapByService    = "service"
)

// PatternSamplesRequestDTO asks for the newest log of each of Hashes among
// the logs matching Query in TimeRange.
type PatternSamplesRequestDTO struct {
	Query     *QueryNode
	TimeRange *TimeRangeDTO
	Hashes    []string
}

// PatternSampleDTO is a pattern's template, newest log and its level.
type PatternSampleDTO struct {
	Pattern string `json:"pattern"`
	Sample  string `json:"sample"`
	Level   string `json:"level"`
}

// PatternTrendsRequestDTO asks for the Logs Patterns tab: message patterns'
// counts over TimeRange (From and To required) in BucketMs buckets.
type PatternTrendsRequestDTO struct {
	Query     *QueryNode    `json:"query,omitempty"`
	TimeRange *TimeRangeDTO `json:"timeRange"`
	// BucketMs: whole minutes; 0 picks one giving at most 60 buckets.
	BucketMs int64 `json:"bucketMs,omitempty"`
	// Limit: the biggest patterns listed (changed ones are listed too); 0 means 30, at most 50.
	Limit int `json:"limit,omitempty"`
}

// PatternTrendDTO is one pattern on the Patterns tab. Change is "new" (not
// seen in the 7 days before the range), "spike" (at least twice Expected),
// "drop" (at most half of it) - both by more than chance - or "".
type PatternTrendDTO struct {
	Hash    string `json:"hash"`
	Pattern string `json:"pattern"`
	Sample  string `json:"sample"`
	// Level: the level most of its lines have.
	Level string `json:"level"`
	// Services: the services logging it, most lines first (at most 5).
	Services []string `json:"services"`
	// Workloads, for a pattern without any service name: the workloads of the
	// pods logging it in the last day of the range (at most 5).
	Workloads []string `json:"workloads,omitempty"`
	Count     int64    `json:"count"`
	// Series: lines per bucket, one per PatternTrendsResponseDTO.Buckets.
	Series []int64 `json:"series"`
	// Yesterday: lines in the compared window (ComparedFrom to ComparedTo),
	// for a range up to a day the same time 24 h earlier.
	Yesterday int64 `json:"yesterday"`
	// PreviousWeek: lines in the 7 days before the range.
	PreviousWeek int64 `json:"previousWeek"`
	// Expected: lines the range would hold at the compared window's rate, or
	// at the 7 days' for a pattern without any there.
	Expected float64 `json:"expected"`
	Change   string  `json:"change"`
}

type PatternTrendsResponseDTO struct {
	BucketMs int64       `json:"bucketMs"`
	Buckets  []time.Time `json:"buckets"`
	// Total: lines in the range; Distinct: patterns among them.
	Total    int64 `json:"total"`
	Distinct int   `json:"distinct"`
	// Other: lines per bucket of the patterns not listed.
	Other      []int64           `json:"other"`
	NewCount   int               `json:"newCount"`
	SpikeCount int               `json:"spikeCount"`
	DropCount  int               `json:"dropCount"`
	Patterns   []PatternTrendDTO `json:"patterns"`
	// Partial: more patterns than one query counts; the smallest are left out.
	Partial bool `json:"partial"`
	// Incomplete: some of the newest logs couldn't be read, so counts are too low.
	Incomplete bool `json:"incomplete,omitempty"`
	// ComparedFrom and ComparedTo: the window Yesterday counts, the same time
	// whole days earlier; for a range over 7 days, or a project too young for
	// that, the 7 days before the range.
	ComparedFrom time.Time `json:"comparedFrom"`
	ComparedTo   time.Time `json:"comparedTo"`
	// NotEnoughHistory: the project's logs start too late to tell changes.
	NotEnoughHistory bool `json:"notEnoughHistory,omitempty"`
	// PatternVersionSince is set when the 24 h or 7 day comparison reaches
	// back before the current pattern version started: patterns it regrouped
	// are left out of the new and dropping ones.
	PatternVersionSince *time.Time `json:"patternVersionSince,omitempty"`
}

// ExplainRequestDTO asks what is over-represented in Current against
// Baseline (both with From and To) among the logs matching Query.
type ExplainRequestDTO struct {
	Query    *QueryNode    `json:"query,omitempty"`
	Current  *TimeRangeDTO `json:"current"`
	Baseline *TimeRangeDTO `json:"baseline"`
	// MinCount: fewest lines in Current for a value to be listed; 0 means 20.
	MinCount int64 `json:"minCount,omitempty"`
}

// ExplainFieldDTO is one field value's lines and share of all lines in each
// range. Field is a filterable field, except k8s_replicaset (a pod name
// without its last part), which narrows on k8s_pod_name containing it.
type ExplainFieldDTO struct {
	Field         string  `json:"field"`
	Value         string  `json:"value"`
	Current       int64   `json:"current"`
	Baseline      int64   `json:"baseline"`
	CurrentShare  float64 `json:"currentShare"`
	BaselineShare float64 `json:"baselineShare"`
}

type ExplainResponseDTO struct {
	CurrentTotal  int64 `json:"currentTotal"`
	BaselineTotal int64 `json:"baselineTotal"`
	// Shrank: Current has clearly fewer lines than Baseline, so Fields and
	// Patterns tell what went missing.
	Shrank bool `json:"shrank,omitempty"`
	// Fields: values whose share grew most, largest gain first; when Shrank,
	// those whose share fell most.
	Fields []ExplainFieldDTO `json:"fields"`
	// Patterns: the new or spiking message patterns with the most extra lines;
	// when Shrank, the dropping ones missing the most. At most 5.
	Patterns []PatternChangeDTO `json:"patterns"`
	Partial  bool               `json:"partial"`
	// Incomplete: some of the newest logs couldn't be read, so counts are too low.
	Incomplete bool `json:"incomplete,omitempty"`
}

// VolumeRequestDTO asks for the Volume & noise tab over the last Days UTC
// days (today included).
type VolumeRequestDTO struct {
	// Days: 0 means 14, at most 31.
	Days int `json:"days,omitempty"`
}

// VolumeSeriesDTO is one service's lines per day; Other marks the rest of
// the services together.
type VolumeSeriesDTO struct {
	VolumeSourceDTO

	Counts []int64 `json:"counts"`
	Total  int64   `json:"total"`
	Other  bool    `json:"other,omitempty"`
}

// VolumeSourceDTO is where lines come from: a service or, for lines without a
// service name, their pods' workload, or neither (Name "").
type VolumeSourceDTO struct {
	Name     string `json:"name"`
	Workload bool   `json:"workload,omitempty"`
	// Source is what a sampling rule names it by (SourceField); "" for the
	// other services together.
	Source string `json:"source,omitempty"`
	// BytesPerLine is a rough stored size, from the raw size of recent lines
	// and how well the project's logs compress.
	BytesPerLine float64 `json:"bytesPerLine"`
}

// VolumeServiceDTO is a row of the services table.
type VolumeServiceDTO struct {
	VolumeSourceDTO

	// Total: lines over VolumeResponseDTO.Days.
	Total int64 `json:"total"`
	// Last7Days: lines in the last 7 full days; Previous7Days: in the 7 before
	// them, absent when logs aren't stored that far back.
	Last7Days     int64  `json:"last7Days"`
	Previous7Days *int64 `json:"previous7Days,omitempty"`
}

type VolumeCountDTO struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

// NoisyPatternDTO is a pattern of one service at one level. Count is its
// lines over the last 7 days (shared out by today's among workloads).
type NoisyPatternDTO struct {
	Hash    string `json:"hash"`
	Pattern string `json:"pattern"`
	Sample  string `json:"sample"`
	Service string `json:"service"`
	// Workload, for lines without a service name: their pods' workload.
	Workload string `json:"workload,omitempty"`
	// Source is what a sampling rule for these lines names as their service.
	Source string `json:"source"`
	Level  string `json:"level"`
	// Hashes: Hash, then the sample's hash under each earlier pattern version,
	// which a rule may still have.
	Hashes []string `json:"hashes"`
	Count  int64    `json:"count"`
	// PerDay: lines in the last 24 hours, 0 for a pattern that stopped.
	PerDay float64 `json:"perDay"`
	// UsualPerDay: lines a day in the 6 days before, absent when that isn't
	// known (logs stored for less than 2 days, or patterns regrouped since).
	UsualPerDay *float64 `json:"usualPerDay,omitempty"`
	// BytesPerLine: as VolumeSourceDTO's, for this pattern's lines.
	BytesPerLine float64 `json:"bytesPerLine"`
}

type VolumeResponseDTO struct {
	Days     []time.Time       `json:"days"`
	Services []VolumeSeriesDTO `json:"services"`
	// TopServices: the services with most lines (at most 50), of ServiceCount.
	TopServices  []VolumeServiceDTO `json:"topServices"`
	ServiceCount int64              `json:"serviceCount"`
	// Levels: lines per level over the last 7 days.
	Levels []VolumeCountDTO `json:"levels"`
	// Today: lines since 00:00 UTC; YesterdaySoFar: lines yesterday up to the same time.
	Today          int64 `json:"today"`
	YesterdaySoFar int64 `json:"yesterdaySoFar"`
	// BytesPerLine / RawBytesPerLine: the project's stored (compressed) and
	// ingested bytes per line; 0 when it has no logs.
	BytesPerLine    float64 `json:"bytesPerLine"`
	RawBytesPerLine float64 `json:"rawBytesPerLine"`
	StoredBytes     int64   `json:"storedBytes"`
	// OldestStored: the first log still stored. Days before it have no lines
	// because they were deleted, or nothing was sent yet.
	OldestStored *time.Time `json:"oldestStored,omitempty"`
	// RetentionDays: how long the project's logs are kept, 0 for ever.
	RetentionDays int `json:"retentionDays"`
	// Noisy: the patterns with most lines in the last 24 hours, those that take
	// most storage, and the noisy ones of the week that stopped.
	Noisy   []NoisyPatternDTO `json:"noisy"`
	Partial bool              `json:"partial"`
	// Incomplete: some of the newest logs couldn't be read, so counts are too low.
	Incomplete bool `json:"incomplete,omitempty"`
}

// HealthMapRequestDTO asks for the Health map tab over TimeRange (From and
// To required): log volume and error share per group and tile.
type HealthMapRequestDTO struct {
	Query     *QueryNode    `json:"query,omitempty"`
	TimeRange *TimeRangeDTO `json:"timeRange"`
	// GroupBy: k8s (namespace and workload), host (host and service) or service.
	GroupBy string `json:"groupBy"`
}

// HealthTileDTO is one workload (or service): its lines, error and warning
// lines, and lines in the same window 24 h earlier.
type HealthTileDTO struct {
	Name     string `json:"name"`
	Total    int64  `json:"total"`
	Errors   int64  `json:"errors"`
	Warnings int64  `json:"warnings"`
	Previous int64  `json:"previous"`
}

type HealthGroupDTO struct {
	Name  string          `json:"name"`
	Total int64           `json:"total"`
	Tiles []HealthTileDTO `json:"tiles"`
}

type HealthMapResponseDTO struct {
	GroupBy string           `json:"groupBy"`
	Groups  []HealthGroupDTO `json:"groups"`
	// HiddenTiles: smaller tiles left out to keep the map readable.
	HiddenTiles int  `json:"hiddenTiles"`
	Partial     bool `json:"partial"`
	// Incomplete: some of the newest logs couldn't be read, so counts are too low.
	Incomplete bool `json:"incomplete,omitempty"`
}

// JoinGroupFields is the GroupField counting by every one of fields.
func JoinGroupFields(fields ...string) string {
	return strings.Join(fields, GroupFieldsSeparator)
}

// SplitGroupKey is a composite group key's n values ("" where missing).
func SplitGroupKey(key string, n int) []string {
	values := strings.SplitN(key, GroupKeySeparator, n)
	for len(values) < n {
		values = append(values, "")
	}
	return values
}

// MissesLogs: the answer is kept only briefly.
func (r *PatternTrendsResponseDTO) MissesLogs() bool { return r.Incomplete }
func (r *VolumeResponseDTO) MissesLogs() bool        { return r.Incomplete }
func (r *HealthMapResponseDTO) MissesLogs() bool     { return r.Incomplete }

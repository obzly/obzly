package rum_reports

import (
	"time"

	"github.com/google/uuid"
)

// Query is what every report takes.
type Query struct {
	AppID uuid.UUID
	// Range is 1h, 24h, 7d or 30d.
	Range string
	// Filter narrows the report to one value (nil: everything).
	Filter *Filter
}

// Everywhere below, null means not measured, or not available for the range
// and filter; it is never 0 instead. Pages, messages and addresses come from
// visitors' browsers.

type Dist struct {
	P75              *float64 `json:"p75"`
	Count            int64    `json:"count"`
	Good             int64    `json:"good"`
	NeedsImprovement int64    `json:"needsImprovement"`
	Poor             int64    `json:"poor"`
}

type Vitals struct {
	LCP  Dist `json:"lcp"`
	INP  Dist `json:"inp"`
	CLS  Dist `json:"cls"`
	FCP  Dist `json:"fcp"`
	TTFB Dist `json:"ttfb"`
}

// Totals: sessions are approximate where hours are added up, typically within
// 2%, or 7% with a filter.
type Totals struct {
	Views          int64 `json:"views"`
	Sessions       int64 `json:"sessions"`
	ErrorSessions  int64 `json:"errorSessions"`
	Requests       int64 `json:"requests"`
	FailedRequests int64 `json:"failedRequests"`
}

type SeriesPoint struct {
	Time   time.Time `json:"time"`
	Views  int64     `json:"views"`
	Errors int64     `json:"errors"`
	LCP    *float64  `json:"lcp"`
	INP    *float64  `json:"inp"`
	CLS    *float64  `json:"cls"`
}

type Share struct {
	Key   string `json:"key"`
	Views int64  `json:"views"`
}

type PageRow struct {
	Page          string   `json:"page"`
	Views         int64    `json:"views"`
	LCP           *float64 `json:"lcp"`
	INP           *float64 `json:"inp"`
	CLS           *float64 `json:"cls"`
	TTFB          *float64 `json:"ttfb"`
	ErrorSessions int64    `json:"errorSessions"`
}

type ReleaseRow struct {
	Release       string   `json:"release"`
	Views         int64    `json:"views"`
	LCP           *float64 `json:"lcp"`
	ErrorSessions int64    `json:"errorSessions"`
}

type ErrorRow struct {
	Group     string     `json:"group"`
	Name      string     `json:"name"`
	Message   string     `json:"message"`
	Page      string     `json:"page"`
	Count     int64      `json:"count"`
	Sessions  int64      `json:"sessions"`
	FirstSeen *time.Time `json:"firstSeen"`
	// IsNew: first seen within the last 24 hours.
	IsNew bool `json:"isNew"`
}

type RequestRow struct {
	Method  string     `json:"method"`
	URL     string     `json:"url"`
	Calls   int64      `json:"calls"`
	Failed  int64      `json:"failed"`
	P75     *float64   `json:"p75"`
	TraceID *string    `json:"traceId"`
	TraceAt *time.Time `json:"traceAt"`
}

type Overview struct {
	From          time.Time `json:"from"`
	To            time.Time `json:"to"`
	BucketSeconds int64     `json:"bucketSeconds"`
	// Partial: part of the range has no data yet, or a storage quota deleted
	// some of its events, so the totals are too low.
	Partial        bool          `json:"partial"`
	Totals         Totals        `json:"totals"`
	Previous       *Totals       `json:"previous"`
	Vitals         Vitals        `json:"vitals"`
	PreviousVitals *Vitals       `json:"previousVitals"`
	Series         []SeriesPoint `json:"series"`
	Pages          []PageRow     `json:"pages"`
	Errors         []ErrorRow    `json:"errors"`
	Requests       []RequestRow  `json:"requests"`
	Browsers       []Share       `json:"browsers"`
	Devices        []Share       `json:"devices"`
	Countries      []Share       `json:"countries"`
	Releases       []ReleaseRow  `json:"releases"`
}

type PagesResponse struct {
	Pages []PageRow `json:"pages"`
	Other *PageRow  `json:"other"`
	// Partial: as Overview's, or pages beyond the most viewed were only counted
	// together, so rows can be missing or too low.
	Partial bool `json:"partial"`
}

type LCPParts struct {
	TTFB   *float64 `json:"ttfb"`
	Delay  *float64 `json:"delay"`
	Load   *float64 `json:"load"`
	Render *float64 `json:"render"`
}

type PageDetail struct {
	Overview   *Overview    `json:"overview"`
	LCPParts   *LCPParts    `json:"lcpParts"`
	LCPElement *string      `json:"lcpElement"`
	Requests   []RequestRow `json:"requests"`
}

type ErrorsResponse struct {
	Errors []ErrorRow `json:"errors"`
	// Partial: as Overview's, or errors beyond the most frequent were left
	// out, so rows can be missing or too low.
	Partial bool `json:"partial"`
}

type Count struct {
	Key   string `json:"key"`
	Count int64  `json:"count"`
}

type ErrorDetail struct {
	Error    ErrorRow     `json:"error"`
	Stack    *string      `json:"stack"`
	Browsers []Count      `json:"browsers"`
	Devices  []Count      `json:"devices"`
	Releases []Count      `json:"releases"`
	Sessions []SessionRow `json:"sessions"`
}

type SessionRow struct {
	ID         string    `json:"id"`
	StartedAt  time.Time `json:"startedAt"`
	DurationMs int64     `json:"durationMs"`
	Views      int64     `json:"views"`
	Errors     int64     `json:"errors"`
	Browser    string    `json:"browser"`
	Device     string    `json:"device"`
	Country    *string   `json:"country"`
	Release    *string   `json:"release"`
}

type SessionsResponse struct {
	Sessions   []SessionRow `json:"sessions"`
	NextCursor *string      `json:"nextCursor"`
	// From is where the list starts: a range over 24 hours lists the last 24.
	From time.Time `json:"from"`
}

type SessionEvent struct {
	At         time.Time `json:"at"`
	Type       string    `json:"type"`
	Page       string    `json:"page"`
	Message    *string   `json:"message"`
	Name       *string   `json:"name"`
	Group      *string   `json:"group"`
	Method     *string   `json:"method"`
	URL        *string   `json:"url"`
	Status     *int64    `json:"status"`
	DurationMs *int64    `json:"durationMs"`
	LCP        *int64    `json:"lcp"`
	TraceID    *string   `json:"traceId"`
}

type SessionDetail struct {
	Session   SessionRow     `json:"session"`
	Events    []SessionEvent `json:"events"`
	Truncated bool           `json:"truncated"`
}

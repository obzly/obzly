package logs_core

// CountsRequestDTO is several log counts over one range, read in one scan:
// the alert rules of a project that share a window.
type CountsRequestDTO struct {
	Queries   []*QueryNode
	TimeRange *TimeRangeDTO
	// ScanBudget is set from QUERY_MAX_SCAN_GB; 0 for none.
	ScanBudget int64
}

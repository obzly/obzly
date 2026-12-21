package logs_querier

// CapResultValue is v as ScanResultRows returns it under a byte limit (long
// text cut, large nested values left out, JSON-safe), and the bytes it
// counts against that limit. Callers that build rows without DuckDB use it
// to give the same rows.
func CapResultValue(v any) (any, int64) {
	v = jsonSafeValue(capValue(v))
	return v, valueBytes(v)
}

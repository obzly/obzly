package logs_querier

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	duckdb "github.com/marcboeker/go-duckdb/v2"
)

// clockNames are DuckDB's functions for the current time that have a time zone.
var clockNames = map[string]bool{
	"now": true, "current_timestamp": true, "get_current_timestamp": true, "transaction_timestamp": true,
}

// clockCall is one of clockNames as written: current_timestamp has no brackets.
var clockCall = regexp.MustCompile(
	`(?i)^(?:current_timestamp\b(?:\s*\(\s*\))?|(?:now|get_current_timestamp|transaction_timestamp)\s*\(\s*\))`)

// ComparableClock makes "timestamp > now() - INTERVAL 5 MINUTE" work: logs hold
// UTC times without a zone, which DuckDB doesn't compare with now(), a time
// with one. In a statement that bind refuses, the current time is read as such
// a UTC time, if that makes it bind. One that binds as written stays as it is.
func ComparableClock(db *sql.DB, statement string, bind func(statement string) error) string {
	lower := strings.ToLower(statement)
	if !strings.Contains(lower, "now") && !strings.Contains(lower, "_timestamp") {
		return statement
	}
	var refusal *duckdb.Error
	if err := bind(statement); !errors.As(err, &refusal) || refusal.Type != duckdb.ErrorTypeBinder {
		return statement
	}
	rewritten := statement
	for _, call := range clockCalls(db, statement) {
		at, end := call[0], call[1]
		rewritten = rewritten[:at] + "(" + rewritten[at:end] + " AT TIME ZONE 'UTC')" + rewritten[end:]
	}
	if rewritten == statement || bind(rewritten) != nil {
		return statement
	}
	return rewritten
}

// clockCalls is where statement calls clockNames, last first, by DuckDB's own
// parser: the same words in a text or as a column of a table are none. Calls
// the statement converts with AT TIME ZONE itself are left out.
func clockCalls(db *sql.DB, statement string) [][2]int {
	var serialized string
	if err := db.QueryRow("SELECT json_serialize_sql(?::VARCHAR)::VARCHAR", statement).Scan(&serialized); err != nil {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(serialized), &parsed); err != nil {
		return nil
	}
	var calls [][2]int
	add := func(node map[string]any) {
		location, _ := node["query_location"].(float64)
		at := int(location)
		if location < 0 || location >= float64(len(statement)) {
			return
		}
		if text := clockCall.FindString(statement[at:]); text != "" {
			calls = append(calls, [2]int{at, at + len(text)})
		}
	}
	var walk func(node any)
	walk = func(node any) {
		switch typed := node.(type) {
		case []any:
			for _, child := range typed {
				walk(child)
			}
		case map[string]any:
			if strings.EqualFold(stringField(typed, "function_name"), "timezone") {
				return
			}
			if isClock(typed) {
				add(typed)
			}
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(parsed)
	slices.SortFunc(calls, func(a, b [2]int) int { return b[0] - a[0] })
	return slices.Compact(calls)
}

// isClock reports whether a parse tree node is one of clockNames; without
// brackets current_timestamp is parsed as a column.
func isClock(node map[string]any) bool {
	name := stringField(node, "function_name")
	if names, _ := node["column_names"].([]any); len(names) == 1 {
		name, _ = names[0].(string)
	}
	return clockNames[strings.ToLower(name)]
}

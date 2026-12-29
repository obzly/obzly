package logs_querier

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"obzly/internal/storage/segments"
)

// sqlStreaming (QUERY_SQL_STREAMING, default on): SQL mode's "logs" is a view
// over the window's segment files instead of a TEMP table holding a copy of
// every row, so aggregates stream and memory no longer grows with the window.
var sqlStreaming atomic.Bool

// streamedScanRate: planned segment bytes per second a streamed statement is
// allowed on top of its own timeout, since it now does the scan a table build
// did before it (at most the build's sqlPrepareTimeout).
const streamedScanRate = 50 << 20

// streamedThreadBytes: memory one thread of a streamed scan may hold, its
// row group's column chunks being read and decoded. Four threads under a
// 200 MB limit ran out of memory where a table, which spills, did not.
const streamedThreadBytes = 128 << 20

// errNotInlinable: a filter argument has no safe SQL literal form, so the
// sandbox falls back to a table.
var errNotInlinable = errors.New("filter argument can't be written as a literal")

func init() {
	sqlStreaming.Store(true)
}

// SetSQLStreaming turns SQL mode's streamed "logs" view on or off (off: the
// TEMP table copy, as before v1.3.5). Call it at startup.
func SetSQLStreaming(on bool) {
	sqlStreaming.Store(on)
}

// streamedThreads caps a streamed sandbox's threads (0: every CPU the process
// may use) at one per streamedThreadBytes of its memory limit (0: none).
func streamedThreads(limitBytes int64, threads int) int {
	if limitBytes <= 0 {
		return threads
	}
	if threads <= 0 {
		// Not NumCPU: that is the machine's cores, not the pod's CPU limit.
		threads = runtime.GOMAXPROCS(0)
	}
	return max(1, min(threads, int(limitBytes/streamedThreadBytes)))
}

// userSQLColumns is the "logs" columns statement reads (nil: all of them),
// from DuckDB's own parse tree, and refuses a table function that isn't in
// segments.AllowedTableFunctions. Anything that reads columns without naming them
// (*, COLUMNS(), #n, NATURAL joins, column aliases on logs, PIVOT, DESCRIBE,
// the row itself as "logs" or its alias) reads all.
func userSQLColumns(db *sql.DB, statement string) ([]string, error) {
	var serialized string
	if err := db.QueryRow("SELECT json_serialize_sql(?::VARCHAR)::VARCHAR", statement).Scan(&serialized); err != nil {
		return nil, fmt.Errorf("failed to parse query: %w", err)
	}
	var parsed struct {
		Error      bool  `json:"error"`
		Statements []any `json:"statements"`
	}
	if err := json.Unmarshal([]byte(serialized), &parsed); err != nil || parsed.Error || len(parsed.Statements) != 1 {
		return nil, errors.New("failed to parse query")
	}
	walker := columnWalker{names: map[string]bool{}, rowNames: map[string]bool{"logs": true}}
	walker.collectAliases(parsed.Statements[0])
	if err := walker.walk(parsed.Statements[0]); err != nil {
		return nil, err
	}
	if walker.all {
		return nil, nil
	}
	columns := []string{}
	for _, column := range rawColumnTypes {
		if walker.names[column.name] {
			columns = append(columns, column.name)
		}
	}
	return columns, nil
}

// columnWalker collects every identifier a column reference names (any part,
// lowercased: DuckDB matches them case-insensitively) and whether the query
// may read columns it doesn't name.
type columnWalker struct {
	names map[string]bool
	// rowNames: "logs" and its aliases, which as a column are the whole row.
	rowNames map[string]bool
	all      bool
}

func (w *columnWalker) collectAliases(node any) {
	switch typed := node.(type) {
	case map[string]any:
		if typed["type"] == "BASE_TABLE" && strings.EqualFold(stringField(typed, "table_name"), "logs") {
			if alias := stringField(typed, "alias"); alias != "" {
				w.rowNames[strings.ToLower(alias)] = true
			}
		}
		for _, child := range typed {
			w.collectAliases(child)
		}
	case []any:
		for _, child := range typed {
			w.collectAliases(child)
		}
	}
}

func (w *columnWalker) walk(node any) error {
	switch typed := node.(type) {
	case map[string]any:
		if err := w.visit(typed); err != nil {
			return err
		}
		for _, child := range typed {
			if err := w.walk(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range typed {
			if err := w.walk(child); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *columnWalker) visit(node map[string]any) error {
	nodeType := stringField(node, "type")
	switch nodeType {
	case "STAR", "POSITIONAL_REFERENCE", "PIVOT", "SHOW_REF":
		w.all = true
	case "COLUMN_REF":
		parts, _ := node["column_names"].([]any)
		for i, part := range parts {
			name, _ := part.(string)
			name = strings.ToLower(name)
			w.names[name] = true
			if i == len(parts)-1 && w.rowNames[name] {
				w.all = true
			}
		}
	case "BASE_TABLE":
		if aliases, _ := node["column_name_alias"].([]any); len(aliases) > 0 &&
			strings.EqualFold(stringField(node, "table_name"), "logs") {
			w.all = true
		}
	case "JOIN":
		if stringField(node, "ref_type") == "NATURAL" {
			w.all = true
		}
		using, _ := node["using_columns"].([]any)
		for _, column := range using {
			if name, ok := column.(string); ok {
				w.names[strings.ToLower(name)] = true
			}
		}
	case "TABLE_FUNCTION":
		function, _ := node["function"].(map[string]any)
		name := strings.ToLower(stringField(function, "function_name"))
		if !segments.AllowedTableFunctions[name] {
			return fmt.Errorf("query calls a disallowed function %q", stringField(function, "function_name"))
		}
	}
	return nil
}

func stringField(node map[string]any, key string) string {
	value, _ := node[key].(string)
	return value
}

// inlineArgs writes args into sqlText's ? placeholders (outside quoted strings
// and identifiers) as literals: a view's definition can't hold parameters.
func inlineArgs(sqlText string, args []any) (string, error) {
	var out strings.Builder
	var quote rune
	next := 0
	for _, r := range sqlText {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '?':
			if next >= len(args) {
				return "", errors.New("more placeholders than arguments")
			}
			literal, err := sqlLiteral(args[next])
			if err != nil {
				return "", err
			}
			next++
			out.WriteString(literal)
			continue
		}
		out.WriteRune(r)
	}
	if next != len(args) {
		return "", errors.New("more arguments than placeholders")
	}
	return out.String(), nil
}

// sqlLiteral is value as a DuckDB literal of the type binding it would give.
// DuckDB strings take no backslash escapes, so doubling quotes is the whole
// escape; a NUL would end the statement text early and is refused.
func sqlLiteral(value any) (string, error) {
	switch typed := value.(type) {
	case string:
		if strings.ContainsRune(typed, 0) {
			return "", errNotInlinable
		}
		return "'" + strings.ReplaceAll(typed, "'", "''") + "'::VARCHAR", nil
	case bool:
		return strconv.FormatBool(typed), nil
	case int:
		return strconv.Itoa(typed) + "::BIGINT", nil
	case int64:
		return strconv.FormatInt(typed, 10) + "::BIGINT", nil
	case float64:
		switch {
		case math.IsNaN(typed):
			return "'nan'::DOUBLE", nil
		case math.IsInf(typed, 1):
			return "'inf'::DOUBLE", nil
		case math.IsInf(typed, -1):
			return "'-inf'::DOUBLE", nil
		}
		return strconv.FormatFloat(typed, 'g', -1, 64) + "::DOUBLE", nil
	case time.Time:
		return "'" + typed.UTC().Format("2006-01-02 15:04:05.000000000") + "'::TIMESTAMP_NS", nil
	default:
		return "", errNotInlinable
	}
}

// sqlStringList is values as a DuckDB list of string literals.
func sqlStringList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = "'" + strings.ReplaceAll(value, "'", "''") + "'"
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

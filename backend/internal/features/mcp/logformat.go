package mcp_server

import (
	"cmp"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// Log rows as tools return them. json (the default) is one object per log;
// compact is a table - columns once, then a row of values per log - with the
// field values every log shares hoisted into common. A page of Kubernetes
// logs repeats the same cluster, namespace and workload on every line, so
// compact fits roughly twice the logs under the result size cap.

const (
	formatJSON    = "json"
	formatCompact = "compact"
)

// logBaseColumns lead every compact table; custom fields follow.
var logBaseColumns = []string{"id", "timestamp", "level", "message", "traceId"}

var errLogFormat = errors.New("format must be json or compact")

// logTable is the compact layout shared by every list of one result.
type logTable struct {
	columns []string
	common  map[string]any
}

// checkLogFormat normalizes a format argument ("" is json).
func checkLogFormat(format string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", formatJSON:
		return formatJSON, nil
	case formatCompact:
		return formatCompact, nil
	default:
		return "", errLogFormat
	}
}

// logPage is a page of log entries (logEntry's shape) in format: {"logs":
// [...]} or {"columns", "rows", "common"}. Shared by search_logs, log_context
// and the query-job result pages.
func logPage(entries []map[string]any, format string) map[string]any {
	if format != formatCompact {
		return map[string]any{"logs": entries}
	}
	table := newLogTable(entries)
	return table.render(map[string]any{"rows": table.rows(entries)})
}

// newLogTable lays out columns for every entry of every list: base columns
// some log has, then custom fields, most common first. A field with the same
// value on every log (of at least two) goes to common instead.
func newLogTable(lists ...[]map[string]any) logTable {
	var all []map[string]any
	for _, list := range lists {
		all = append(all, list...)
	}
	present := map[string]bool{}
	counts := map[string]int{}
	values := map[string]any{}
	shared := map[string]bool{}
	for _, entry := range all {
		for _, key := range logBaseColumns {
			if _, ok := entry[key]; ok {
				present[key] = true
			}
		}
		fields, _ := entry["fields"].(map[string]any)
		for name, value := range fields {
			if counts[name] == 0 {
				values[name], shared[name] = value, true
			} else if shared[name] && !reflect.DeepEqual(values[name], value) {
				shared[name] = false
			}
			counts[name]++
		}
	}
	table := logTable{common: map[string]any{}}
	for _, key := range logBaseColumns {
		if present[key] {
			table.columns = append(table.columns, key)
		}
	}
	var custom []string
	for name, count := range counts {
		if len(all) > 1 && count == len(all) && shared[name] {
			table.common[name] = values[name]
			continue
		}
		custom = append(custom, name)
	}
	slices.SortFunc(custom, func(a, b string) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), strings.Compare(a, b))
	})
	for _, name := range custom {
		column := name
		if slices.Contains(logBaseColumns, name) {
			column = "fields." + name
		}
		table.columns = append(table.columns, column)
	}
	return table
}

func (t logTable) rows(entries []map[string]any) [][]any {
	rows := make([][]any, 0, len(entries))
	for _, entry := range entries {
		rows = append(rows, t.row(entry))
	}
	return rows
}

func (t logTable) row(entry map[string]any) []any {
	fields, _ := entry["fields"].(map[string]any)
	row := make([]any, len(t.columns))
	for i, column := range t.columns {
		if slices.Contains(logBaseColumns, column) {
			row[i] = entry[column]
			continue
		}
		row[i] = fields[strings.TrimPrefix(column, "fields.")]
	}
	return row
}

// render adds the table's columns and common fields to out.
func (t logTable) render(out map[string]any) map[string]any {
	out["columns"] = t.columns
	if len(t.common) > 0 {
		out["common"] = maps.Clone(t.common)
	}
	return out
}

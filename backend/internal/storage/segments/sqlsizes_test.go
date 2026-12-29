package segments

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Regression: DuckDB computes such an expression while it prepares the
// statement (or for a block of rows at once), past the time and memory limits.
func Test_ParsesAsSingleSelect_WithAnExpressionThatMakesAHugeValue_RefusesIt(t *testing.T) {
	db := sizesTestDB(t)
	for name, statement := range map[string]string{
		"repeat":              "SELECT length(repeat('a', 1500000000)) FROM logs",
		"repeat, computed":    "SELECT length(repeat('a', 15 * 100000000)) FROM logs",
		"repeat, a power":     "SELECT length(repeat('a', (10 ** 9)::BIGINT)) FROM logs",
		"repeat, cast":        "SELECT length(repeat('a', '1500000000'::INT)) FROM logs",
		"repeat of repeat":    "SELECT length(repeat(repeat(message, 5000), 5000)) FROM logs",
		"upper case":          "SELECT length(REPEAT('a', 1500000000)) FROM logs",
		"hugeint":             "SELECT range(170000000000000000000) FROM logs",
		"negative step":       "SELECT range(1500000000, 0, -1) FROM logs",
		"resized":             "SELECT list_resize([1], 1500000000) FROM logs",
		"bar":                 "SELECT bar(count(*), 0, 100, 1500000000) FROM logs",
		"loop in a loop":      "SELECT list_transform(range(20000), x -> list_transform(range(20000), y -> x * y)) FROM logs",
		"comprehension":       "SELECT [[X * y for y in range(20000)] for x in range(20000)] FROM logs",
		"loops on their own":  "SELECT [[0 for y in range(20000)] for x in range(20000)] FROM logs",
		"column in a loop":    "SELECT list_transform(range(20000), x -> length(lpad(message, 20000, ' '))) FROM logs",
		"in a COALESCE":       "SELECT coalesce(level, repeat('a', 1500000000)) FROM logs",
		"filter in a loop":    "SELECT list_transform(range(20000), x -> len(list_filter(range(20000), y -> y < x))) FROM logs",
		"texts of a loop":     "SELECT list_transform(range(20000), x -> lpad(x::VARCHAR, 20000, '0')) FROM logs",
		"loop over a loop":    "SELECT list_transform(list_transform(range(20000), x -> x + 1), x -> repeat(x::VARCHAR, 20000)) FROM logs",
		"scaled number":       "SELECT repeat('a', (1500000000.0000000000000)::BIGINT) FROM logs",
		"padding":             "SELECT lpad(message, 2000000000) FROM logs",
		"format":              "SELECT format('{:>2000000000}', message) FROM logs",
		"shift":               "SELECT length(repeat('a', 1 << 30)) FROM logs",
		"in a start value":    "SELECT list_reduce([level], (a, b) -> a || b, repeat('a', 1500000000)) FROM logs",
		"in a CASE":           "SELECT CASE WHEN level = 'error' THEN repeat('a', 1500000000) END FROM logs",
		"in an ORDER BY":      "SELECT list(level ORDER BY repeat('a', 1500000000)) FROM logs",
		"bits":                "SELECT bitstring('1', 1500000000) FROM logs",
		"format, filled":      "SELECT format('{:0>1500000000}', message) FROM logs",
		"format, precision":   "SELECT format('{:5.1500000000f}', 1.5) FROM logs",
		"printf":              "SELECT printf('%-1500000000s', message) FROM logs",
		"in an aggregate":     "SELECT count(*) FILTER (WHERE message = repeat('a', 1500000000)) FROM logs",
		"in the limit":        "SELECT 1 FROM logs LIMIT length(repeat('a', 1500000000))",
		"in a table function": "SELECT count(*) FROM range(length(repeat('a', 1500000000))), logs",
		"in a subquery":       "SELECT * FROM (SELECT repeat('a', 1500000000) AS b FROM logs)",
		"in a CTE":            "WITH a AS (SELECT repeat('a', 1500000000) AS b) SELECT * FROM a",
		"in a filter":         "SELECT 1 FROM logs WHERE message = repeat('a', 1500000000)",
		"in a window":         "SELECT sum(1) OVER (ORDER BY repeat('a', 1500000000)) FROM logs",
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, ParsesAsSingleSelect(db, statement, "logs"), "are allowed")
		})
	}
}

func Test_ParsesAsSingleSelect_WithEverydayListsAndTexts_AcceptsThem(t *testing.T) {
	db := sizesTestDB(t)
	for _, statement := range []string{
		"SELECT repeat('#', (count(*) / 10)::INT), bar(count(*), 0, 100000000, 50) FROM logs",
		"SELECT lpad(hour(timestamp)::VARCHAR, 2, '0') FROM logs",
		"SELECT list_transform(range(1440), m -> lpad((m // 60)::VARCHAR, 2, '0') || ':00') FROM logs",
		"SELECT unnest(range(1767225600, 1767312000, 60)) FROM logs",
		"SELECT unnest(generate_series(1767225600000 - 86400000, 1767225600000, 60000)) FROM logs",
		"SELECT * FROM range(100000000) t(i), logs",
		"SELECT unnest(generate_series(TIMESTAMP '2026-01-01', TIMESTAMP '2026-02-01', INTERVAL 1 MINUTE)) FROM logs",
		"SELECT list_reduce(list(message), (a, b) -> CASE WHEN a = '' THEN b ELSE a || ', ' || b END) FROM logs",
		"SELECT list_reduce(range(1000), (a, b) -> a + a + b) FROM logs",
		"SELECT list_transform(range(len(string_split(message, ' '))), i -> string_split(message, ' ')[i + 1]) FROM logs",
		"SELECT replace(replace(message, 'a', 'b'), 'c', repeat(' ', 100)), format('{:>20} at 12:3000000', level) FROM logs",
		"SELECT printf('%5.2f%% of 5000000', 1.5), message LIKE '%5000000%' FROM logs WHERE length(message) > 5000000",
		"SELECT substr(message, 1, 5000000), concat(lpad(level, 100), lpad(message, 1000), rpad(level, 100)) FROM logs",
		"SELECT json_extract_string(fields, '$.a'), quantile_cont(length(message), [0.5, 0.95]) FROM logs GROUP BY 1",
		"SELECT -range(5)[1], range(0), range(10, 0, -1), range(NULL), repeat(message, 0) FROM logs",
		// Redaction and normalising: what a replacement makes of a column's text isn't known.
		"SELECT " + nestedReplace("regexp_replace", 9, "message", "'[a-f0-9]+', '[REDACTED_EMAIL]', 'g'") + " FROM logs",
		"SELECT " + nestedReplace("replace", 9, "message", "'checkout', 'Checkout service'") + " FROM logs",
		// Time spines, with their ends in any unit or read from the data.
		"SELECT unnest(generate_series(epoch_ms(1767225600000), epoch_ms(1767312000000), INTERVAL 1 HOUR)) FROM logs",
		"SELECT unnest(generate_series(to_timestamp(1764633600), now(), INTERVAL 1 DAY)) FROM logs",
		"SELECT unnest(range(make_timestamp(1767225600000000), make_timestamp(1767312000000000), INTERVAL 15 MINUTE)) FROM logs",
		"SELECT generate_series(now() - INTERVAL 2592000 SECOND, now(), INTERVAL 1 DAY) FROM logs",
		"SELECT * FROM unnest(generate_series(now() - INTERVAL 86400000 MILLISECOND, now(), INTERVAL 5 MINUTE)), logs",
		"SELECT unnest(range(1767225600, max(epoch(timestamp))::BIGINT, 300)) FROM logs",
		// Counts computed from a column.
		"SELECT repeat(' ', ((epoch_ms(timestamp) - 1767225600000) / 60000)::INT) || '|' FROM logs",
		"SELECT rpad('', ((epoch(timestamp) - 1767225600) / 600)::INT, '.') FROM logs",
		"SELECT repeat('#', (hash(message) % 1000003 % 40)::INT), repeat('#', 5000003 % 40) FROM logs",
		"SELECT list_transform([100, 10000000], x -> repeat('#', log10(x)::INT)) FROM logs",
		"SELECT list_transform([100, 10000000], x -> rpad('', 40 - x)) FROM logs",
		// JSON and links built with a format string.
		`SELECT printf('{"from": 1767225600000, "level": "%s"}', level) FROM logs`,
		`SELECT format('{{"from":1767225600000,"service":"{}","n":{}}}', level, count(*)) FROM logs GROUP BY level`,
		"SELECT format('https://obzly.example.com/logs?range=%221767225600000%22&q={}', level) FROM logs",
		"SELECT printf('100%%5000000d %s', level), format('{{:5000000}} {}', level) FROM logs",
		"SELECT printf('%.2000000s', message), format('{:.2000000}', message), printf('%-20.2000000s', message) FROM logs",
		"SELECT len(repeat([1], 2000000)), len(repeat(range(0, 60), 20160)), bitstring('0', 2000000) FROM logs",
		// Reading the result so far isn't joining it to itself.
		"SELECT list_reduce([[1], [2], [3], [4], [5], [6], [7], [8], [9], [10], [11], [12], [13], [14], [15], [16], " +
			"[17], [18], [19], [20], [21], [22]], (a, b) -> list_concat(a, [a[-1] + b[1]])) FROM logs",
		"SELECT list_reduce(list(level), (a, b) -> a || repeat(' ', 20 - length(a) % 20) || b) FROM logs",
		"SELECT list_reduce(['checkout', 'payments', 'inventory'], (a, b) -> a || ' ' || a || b) FROM logs",
		"SELECT concat(len(range(600000)), len(range(600000))) FROM logs",
		// A lambda's parameters hold the list's entries and their positions, not sizes.
		"SELECT list_transform([1735689600, 1735693200], (t, i) -> repeat('  ', i) || t::VARCHAR) FROM logs",
		"SELECT list_transform([5, 250, 90000000], x -> repeat('#', if(x > 1000, 40, x // 25))) FROM logs",
		"SELECT [strftime(to_timestamp(t), '%H:%M') for t in range(1735689600, 1735776000) if t % 3600 = 0] FROM logs",
		"SELECT list_transform(range(20000), x -> CASE WHEN x = 5 THEN repeat(x::VARCHAR, 20000) END) FROM logs",
		"SELECT list_transform(range(20000), x -> coalesce(x::VARCHAR, repeat(x::VARCHAR, 20000))) FROM logs",
		"SELECT [t for t in range(1767225600, 1767225600 + 180 * 86400) if t % 3600 = 0] FROM logs",
		// DuckDB computes what doesn't read the parameter once.
		"SELECT list_transform(range(1440), x -> len(list_filter(range(1440), y -> y % 60 = 0))) FROM logs",
		"SELECT list_filter(range(1, 65536), p -> NOT list_contains(range(8000, 9000), p)) FROM logs",
		"SELECT list_transform(range(86400), s -> TIMESTAMP '2026-01-01 00:00:00' + to_seconds(s)) FROM logs",
		"SELECT list_transform(range(86400), i -> ['night', 'morning', 'afternoon', 'evening'][i // 21600 + 1]) FROM logs",
		// Texts written out, with their length in characters.
		"SELECT replace(replace(replace(replace('Service {service} in {region}', '{service}', 'checkout-service'), " +
			"'{region}', 'eu-central-1'), 'a', '&amp;'), 'e', '&#101;') FROM logs",
		"SELECT repeat('─', 400000), repeat('', 1500000000) FROM logs",
		"SELECT rpad('', (60 * 0.7071067811865475244)::INT, '.'), range('inf'::DOUBLE::BIGINT) FROM logs",
	} {
		require.NoError(t, ParsesAsSingleSelect(db, statement, "logs"), statement)
	}
}

// Each is allowed alone, but DuckDB computes them all before the time limit counts.
func Test_ParsesAsSingleSelect_WithManyLargeValues_RefusesThemTogether(t *testing.T) {
	db := sizesTestDB(t)
	columns := "len(range('inf', 'inf')), " + strings.Repeat("len(range(1000000)), ", 19)
	require.NoError(t, ParsesAsSingleSelect(db, "SELECT "+columns+"1 FROM logs", "logs"))
	require.ErrorContains(t, ParsesAsSingleSelect(db, "SELECT "+columns+columns+"1 FROM logs", "logs"), "at most 20000000 are allowed")
}

// Regression: the check walked the rest of the statement at each level.
func Test_CheckMadeSizes_WithDeepNestingAroundALongList_TakesNoLongerThanReadingIt(t *testing.T) {
	list := map[string]any{"type": "ARRAY_CONSTRUCTOR", "children": []any{}}
	one := map[string]any{"type": "VALUE_CONSTANT", "value": map[string]any{"value": 1.0}}
	for range 100_000 {
		list["children"] = append(list["children"].([]any), one)
	}
	var tree any = list
	for range 900 {
		tree = map[string]any{"type": "FUNCTION", "function_name": "lpad", "children": []any{one, tree}}
	}
	start := time.Now()
	require.NoError(t, checkMadeSizes(tree))
	require.Less(t, time.Since(start), 2*time.Second)
}

func nestedReplace(function string, times int, text, arguments string) string {
	for range times {
		text = function + "(" + text + ", " + arguments + ")"
	}
	return text
}

func sizesTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

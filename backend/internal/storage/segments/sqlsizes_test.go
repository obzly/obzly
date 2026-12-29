package segments

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

// Regression: DuckDB computes such an expression while it prepares the
// statement (or for a block of rows at once), past the time and memory limits.
func Test_ParsesAsSingleSelect_WithAnExpressionThatMakesAHugeValue_RefusesIt(t *testing.T) {
	db := sizesTestDB(t)
	for name, statement := range map[string]string{
		"repeat":           "SELECT length(repeat('a', 1500000000)) FROM logs",
		"repeat, computed": "SELECT length(repeat('a', 15 * 100000000)) FROM logs",
		"repeat, a power":  "SELECT length(repeat('a', (10 ** 9)::BIGINT)) FROM logs",
		"repeat, cast":     "SELECT length(repeat('a', '1500000000'::INT)) FROM logs",
		"repeat of repeat": "SELECT length(repeat(repeat(message, 5000), 5000)) FROM logs",
		"upper case":       "SELECT length(REPEAT('a', 1500000000)) FROM logs",
		"hugeint":          "SELECT range(170000000000000000000) FROM logs",
		"lists of lists": "SELECT list_sum(list_transform(range(20000), x -> list_sum(range(20000 + x)))) " +
			"FROM logs",
		"per row":             "SELECT list_transform(range(20000), x -> range(x + length(message))) FROM logs",
		"nested lambdas":      "SELECT list_transform(range(2000), x -> list_transform(range(2000), y -> x * y)) FROM logs",
		"comprehension":       "SELECT [[x * y for y in range(2000)] for x in range(2000)] FROM logs",
		"doubling":            "SELECT list_reduce(range(40)::VARCHAR[], (x, y) -> x || x) FROM logs",
		"replace":             "SELECT replace(repeat('a', 30000), 'a', repeat('b', 30000)) FROM logs",
		"padding":             "SELECT lpad(message, 2000000000) FROM logs",
		"format":              "SELECT format('{:>2000000000}', message) FROM logs",
		"in the limit":        "SELECT 1 FROM logs LIMIT length(repeat('a', 1500000000))",
		"in a table function": "SELECT count(*) FROM range(length(repeat('a', 1500000000))), logs",
		"in a subquery":       "SELECT * FROM (SELECT repeat('a', 1500000000) AS b FROM logs)",
		"in a CTE":            "WITH a AS (SELECT repeat('a', 1500000000) AS b) SELECT * FROM a",
		"in a filter":         "SELECT 1 FROM logs WHERE message = repeat('a', 1500000000)",
		"in a window":         "SELECT sum(1) OVER (ORDER BY repeat('a', 1500000000)) FROM logs",
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, ParsesAsSingleSelect(db, statement, "logs"), "at most 1000000 are allowed")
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
	} {
		require.NoError(t, ParsesAsSingleSelect(db, statement, "logs"), statement)
	}
}

func sizesTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

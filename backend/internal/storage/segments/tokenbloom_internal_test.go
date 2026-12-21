package segments

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// tokenRunsBefore135 is how tokens were listed before 1.3.5 (two reads, four
// regexes); the single pass must list the same set.
const tokenRunsBefore135 = `SELECT token FROM (
		SELECT unnest(regexp_extract_all(message, '[A-Za-z0-9]{12,}')) AS token FROM read_parquet(?)
		UNION ALL
		SELECT unnest(regexp_extract_all(message, '[A-Za-z0-9-]*` + uuidCore + `[A-Za-z0-9-]*')) FROM read_parquet(?)
	) WHERE (regexp_full_match(token, '[A-Za-z0-9]{12,}') AND regexp_matches(token, '[0-9]'))
		OR regexp_full_match(token, '` + uuidCore + `')`

func Test_TokenRuns_OneScan_ListsTheTokensTheFourRegexScansDid(t *testing.T) {
	path := writeTokenMessages(t, []string{
		"GET /trans/payout?purchaseId=6ac2e65bcf50f676fdd207d8&x=1",
		"request 8e74b59e-31a7-4e60-81f3-f858eb4655fc done",
		"req-8e74b59e-31a7-4e60-81f3-f858eb4655fc-retry2 and 8E74B59E-31A7-4E60-81F3-F858EB4655FD",
		"two 11111111-2222-3333-4444-555555555555-66666666-7777-8888-9999-000000000000 glued",
		"order 123456789012 shipped, AuthenticationFailed, abc123, 12345678901 short",
		"dashes--abcdefghijk1--ab-cdefghijkl12-x 9f0a1b2c3d4e5f60718293a4b5c6d7e8f9",
		"", "no ids here at all", "unicode é123456789012é and 中文1234567890123",
	})
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	before := listTokens(t, db, tokenRunsBefore135, path, path)
	after := listTokens(t, db, fmt.Sprintf(distinctTokensSQL, fmt.Sprintf(tokenRunsSQL, "message")), path)

	require.NotEmpty(t, before)
	require.Equal(t, before, after)
}

// Benchmark_BuildTokenBloom_300k builds the filter of a 300,000-row file
// (one UUID and one long ID per row, repeats included). Before 1.3.5 (four
// regex scans, and no file written): about 0.59 s on an M5 Pro, now 0.36 s.
func Benchmark_BuildTokenBloom_300k(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "segment.parquet")
	db, err := sql.Open("duckdb", "")
	require.NoError(b, err)
	defer func() { _ = db.Close() }()
	_, err = db.Exec(fmt.Sprintf(`COPY (SELECT 'GET /orders/' || md5((i %% 50000)::VARCHAR) || ' by ' ||
		uuid()::VARCHAR || ' took ' || (i %% 300)::VARCHAR || 'ms status=200 region=eu-west-1' AS message
		FROM range(300000) t(i)) TO '%s' (FORMAT PARQUET)`, path))
	require.NoError(b, err)
	require.NoError(b, SetHandleLimits(db, "", 2))
	for b.Loop() {
		if _, err := BuildTokenBloom(context.Background(), db, "logs", path); err != nil {
			b.Fatal(err)
		}
	}
}

func listTokens(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	require.NoError(t, err)
	var tokens []string
	for rows.Next() {
		var token string
		var count int64
		if len(columns) == 2 {
			require.NoError(t, rows.Scan(&token, &count))
		} else {
			require.NoError(t, rows.Scan(&token))
		}
		tokens = append(tokens, token)
	}
	require.NoError(t, rows.Err())
	slices.Sort(tokens)
	return slices.Compact(tokens)
}

func writeTokenMessages(t *testing.T, messages []string) string {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	path := filepath.Join(t.TempDir(), "tokens.parquet")
	values := make([]string, len(messages))
	for i, message := range messages {
		values[i] = fmt.Sprintf("('%s')", strings.ReplaceAll(message, "'", "''"))
	}
	_, err = db.Exec(fmt.Sprintf("COPY (SELECT * FROM (VALUES %s) v(message)) TO '%s' (FORMAT PARQUET)",
		strings.Join(values, ", "), path))
	require.NoError(t, err)
	return path
}

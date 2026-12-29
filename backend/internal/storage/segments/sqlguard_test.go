package segments_test

import (
	"database/sql"
	"strings"
	"testing"
	"unicode/utf8"

	"obzly/internal/storage/segments"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ValidateSingleStatementSelect_PlainSelect_Accepted(t *testing.T) {
	stmt, err := segments.ValidateSingleStatementSelect("SELECT * FROM logs WHERE level = 'ERROR'")
	require.NoError(t, err)
	assert.Equal(t, "SELECT * FROM logs WHERE level = 'ERROR'", stmt)
}

func Test_ValidateSingleStatementSelect_CaseInsensitiveSelect_Accepted(t *testing.T) {
	_, err := segments.ValidateSingleStatementSelect("select 1")
	require.NoError(t, err)
}

func Test_ValidateSingleStatementSelect_TrailingSemicolon_Trimmed(t *testing.T) {
	stmt, err := segments.ValidateSingleStatementSelect("SELECT 1;")
	require.NoError(t, err)
	assert.Equal(t, "SELECT 1", stmt)
}

func Test_ValidateSingleStatementSelect_TrailingSemicolonWithWhitespace_Trimmed(t *testing.T) {
	stmt, err := segments.ValidateSingleStatementSelect("SELECT 1;   \n  ")
	require.NoError(t, err)
	assert.Equal(t, "SELECT 1", stmt)
}

func Test_ValidateSingleStatementSelect_SemicolonInsideStringLiteral_NotSplit(t *testing.T) {
	stmt, err := segments.ValidateSingleStatementSelect(
		`SELECT * FROM logs WHERE message = 'error; retrying'`,
	)
	require.NoError(t, err)
	assert.Equal(t, `SELECT * FROM logs WHERE message = 'error; retrying'`, stmt)
}

func Test_ValidateSingleStatementSelect_MultipleStatements_Rejected(t *testing.T) {
	_, err := segments.ValidateSingleStatementSelect("SELECT 1; DROP TABLE logs")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "single SQL statement")
}

func Test_ValidateSingleStatementSelect_EscapedQuoteInsideString_HandledCorrectly(t *testing.T) {
	// A doubled '' is an escaped quote, so the ';' after it is still inside the
	// string.
	stmt, err := segments.ValidateSingleStatementSelect(
		`SELECT * FROM logs WHERE message = 'it''s broken; again'`,
	)
	require.NoError(t, err)
	assert.Equal(t, `SELECT * FROM logs WHERE message = 'it''s broken; again'`, stmt)
}

func Test_ValidateSingleStatementSelect_NotASelect_Rejected(t *testing.T) {
	for _, sql := range []string{
		"DROP TABLE logs",
		"INSERT INTO logs VALUES (1)",
		"UPDATE logs SET level = 'ERROR'",
		"DELETE FROM logs",
		"PRAGMA database_list",
		"ATTACH '/tmp/x.db' AS x",
		"",
		"   ",
	} {
		_, err := segments.ValidateSingleStatementSelect(sql)
		assert.Error(t, err, "expected %q to be rejected", sql)
	}
}

func Test_ValidateSingleStatementSelect_WithQuery_Accepted(t *testing.T) {
	for _, sql := range []string{
		"WITH waf AS (SELECT * FROM logs) SELECT count(*) FROM waf",
		"with recent as (select * from logs where level = 'error') select level from recent;",
		"WITH\n  a AS (SELECT 1 AS n)\nSELECT n FROM a",
		"WITH paths AS (SELECT message FROM logs WHERE ends_with(message, ';')) SELECT count(*) FROM paths",
	} {
		_, err := segments.ValidateSingleStatementSelect(sql)
		assert.NoError(t, err, sql)
	}
}

func Test_ValidateSingleStatementSelect_WithQueryHidingAWrite_Rejected(t *testing.T) {
	for _, sql := range []string{
		"WITH x AS (SELECT 1) INSERT INTO logs SELECT * FROM x",
		"WITH x AS (SELECT 1) DELETE FROM logs",
		"WITH x AS (SELECT 1) SELECT * FROM x; DROP TABLE logs",
		"WITH x AS (SELECT * FROM read_parquet('/tmp/x.parquet')) SELECT * FROM x",
	} {
		_, err := segments.ValidateSingleStatementSelect(sql)
		assert.Error(t, err, "expected %q to be rejected", sql)
	}
}

func Test_ValidateSingleStatementSelect_OtherStart_SaysSelectOrWith(t *testing.T) {
	for _, sql := range []string{"VALUES (1)", "FROM logs SELECT *", "withx AS (SELECT 1) SELECT 1"} {
		_, err := segments.ValidateSingleStatementSelect(sql)
		assert.ErrorContains(t, err, "must start with SELECT or WITH", sql)
	}
}

func Test_ValidateSingleStatementSelect_BlockedKeywordInStructure_Rejected(t *testing.T) {
	for _, sql := range []string{
		"SELECT * FROM logs; CALL some_proc()",
		"SELECT * FROM read_parquet('x') AS logs, (SELECT 1) WHERE 1=1; ATTACH 'x'",
	} {
		_, err := segments.ValidateSingleStatementSelect(sql)
		assert.Error(t, err, "expected %q to be rejected", sql)
	}
}

// Log messages often contain "delete", "update", "set" or "create"; inside
// quoted data they must not trip the keyword blocklist.
func Test_ValidateSingleStatementSelect_KeywordInsideStringLiteral_NotFalselyRejected(t *testing.T) {
	for _, sql := range []string{
		`SELECT * FROM logs WHERE message = 'delete the cache'`,
		`SELECT * FROM logs WHERE message = 'update config and reset session'`,
		`SELECT * FROM logs WHERE message = 'create a new session'`,
		`SELECT * FROM logs WHERE message = 'call the payments API'`,
		`SELECT * FROM logs WHERE message = 'insert token into header'`,
	} {
		_, err := segments.ValidateSingleStatementSelect(sql)
		assert.NoError(t, err, "expected %q to be accepted", sql)
	}
}

func Test_ValidateSingleStatementSelect_ComplexRealQuery_Accepted(t *testing.T) {
	stmt, err := segments.ValidateSingleStatementSelect(`
		SELECT level, count(*) AS cnt
		FROM logs
		WHERE timestamp >= '2026-01-01' AND message LIKE '%timeout%'
		GROUP BY level
		ORDER BY cnt DESC
		LIMIT 10
	`)
	require.NoError(t, err)
	assert.Contains(t, stmt, "GROUP BY level")
}

// This payload once passed as one SELECT and dropped a table: the quote
// inside the "--" comment desynced quote tracking, hiding the ';' and DROP.
func Test_ValidateSingleStatementSelect_CommentHidingSemicolonAndKeyword_Rejected(t *testing.T) {
	_, err := segments.ValidateSingleStatementSelect("SELECT 1 -- '\n; DROP TABLE logs; -- '")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "comments")
}

func Test_ValidateSingleStatementSelect_BlockCommentHidingSemicolon_Rejected(t *testing.T) {
	_, err := segments.ValidateSingleStatementSelect("SELECT 1 /* ' */ ; DROP TABLE logs")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "comments")
}

func Test_ValidateSingleStatementSelect_TrailingLineComment_Rejected(t *testing.T) {
	_, err := segments.ValidateSingleStatementSelect("SELECT 1 -- just a harmless comment")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "comments")
}

// "--" or "/*" inside a string value is data, not a SQL comment.
func Test_ValidateSingleStatementSelect_DashDashInsideStringLiteral_NotRejected(t *testing.T) {
	stmt, err := segments.ValidateSingleStatementSelect(
		`SELECT * FROM logs WHERE message = 'error -- retrying'`,
	)
	require.NoError(t, err)
	assert.Equal(t, `SELECT * FROM logs WHERE message = 'error -- retrying'`, stmt)
}

// DuckDB ends these strings somewhere other than a '...'-only scanner
// thinks, so the ';' and SET after them used to pass as quoted data.
func Test_ValidateSingleStatementSelect_NonStandardStringsHidingStatement_Rejected(t *testing.T) {
	for _, sql := range []string{
		`SELECT E'\''; SET memory_limit='64GB'; SELECT ''`,
		`SELECT e'\''; SET memory_limit='64GB'; SELECT ''`,
		`SELECT 1e'\''; SET memory_limit='64GB'; SELECT ''`,
		`SELECT $$'$$; SET memory_limit='64GB'; SELECT $$'$$`,
		`SELECT $q$'$q$; SET memory_limit='64GB'; SELECT $q$'$q$`,
		`SELECT $1`,
		`SELECT * FROM logs WHERE message = 'unterminated`,
		`SELECT * FROM logs WHERE "message = 1`,
	} {
		_, err := segments.ValidateSingleStatementSelect(sql)
		assert.Error(t, err, "expected %q to be rejected", sql)
	}
}

func Test_ValidateSingleStatementSelect_TypedLiteralsAndDollarInStrings_Accepted(t *testing.T) {
	for _, sql := range []string{
		`SELECT * FROM logs WHERE timestamp >= TIMESTAMP '2026-01-01 00:00:00'`,
		`SELECT * FROM logs WHERE timestamp >= DATE'2026-01-01'`,
		`SELECT json_extract(fields, '$.user') FROM logs WHERE message = 'cost $5'`,
		`SELECT * FROM logs WHERE message LIKE '%\%'`,
	} {
		_, err := segments.ValidateSingleStatementSelect(sql)
		assert.NoError(t, err, "expected %q to be accepted", sql)
	}
}

func Test_ParsesAsSingleSelect_UsesDuckDBParser(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	require.NoError(t, segments.ParsesAsSingleSelect(db, "SELECT level, count(*) FROM logs GROUP BY level", "logs"))
	require.NoError(t, segments.ParsesAsSingleSelect(db, "WITH x AS (SELECT 1) SELECT * FROM x"))

	for _, statement := range []string{
		"SELECT 1; SELECT 2",
		"SET memory_limit = '64GB'",
		`SELECT E'\''; SET memory_limit='64GB'; SELECT ''`,
		"SELECT * FROM logs WHERE message = 'unterminated",
	} {
		assert.Error(t, segments.ParsesAsSingleSelect(db, statement), "expected %q to be rejected", statement)
	}
}

// DuckDB counts characters, not bytes, so the caret must too.
func Test_ParsesAsSingleSelect_SyntaxError_PointsAtItsPlace(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	const quoteHint = " - put double quotes around a name that is an SQL keyword"

	for statement, want := range map[string]string{
		"SELECT level end FROM logs": `Parser Error: syntax error at or near "end" (line 1, column 14)` + quoteHint +
			"\n\nLINE 1: SELECT level end FROM logs\n                     ^",
		"SELECT 'é日本👩', level end FROM logs": `Parser Error: syntax error at or near "end" (line 1, column 22)` +
			quoteHint + "\n\nLINE 1: SELECT 'é日本👩', level end FROM logs\n" + strings.Repeat(" ", 8+21) + "^",
		"SELECT level\nFROM logs\n\tWHERE WHERE\nLIMIT 1": `Parser Error: syntax error at or near "WHERE" (line 3, column 8)` +
			quoteHint + "\n\nLINE 3:  WHERE WHERE\n               ^",
		"SELECT (1": "Parser Error: syntax error at end of input (line 1, column 10)\n\nLINE 1: SELECT (1\n                 ^",
	} {
		assert.EqualError(t, segments.ParsesAsSingleSelect(db, statement, "logs"), want)
	}

	long := "SELECT '" + strings.Repeat("日", 5000) + "' x y, '" + strings.Repeat("é", 5000) + "' FROM logs"
	err = segments.ParsesAsSingleSelect(db, long, "logs")
	require.ErrorContains(t, err, "日' x y, 'é")
	assert.Less(t, utf8.RuneCountInString(err.Error()), 350)
	assert.True(t, utf8.ValidString(err.Error()))
	lines := strings.Split(err.Error(), "\n")
	assert.Equal(t, 'y', []rune(lines[2])[len(lines[3])-1], "the caret is under the token")

	for _, character := range []string{"a", "é"} {
		err = segments.ParsesAsSingleSelect(db, "SELECT 1 x '"+strings.Repeat(character, 5000)+"'", "logs")
		require.ErrorContains(t, err, "Parser Error: syntax error at or near")
		assert.Less(t, utf8.RuneCountInString(err.Error()), 450, "a long token is cut too")
	}
}

// Catalog views are table names, not calls: pg_settings read the sandbox's
// settings (its spill path) past the function blocklist.
func Test_ParsesAsSingleSelect_CatalogViewsAndOtherTables_AreRefused(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	for _, statement := range []string{
		"SELECT * FROM pg_settings",
		"SELECT * FROM pg_catalog.pg_settings",
		"SELECT name FROM logs WHERE level IN (SELECT name FROM pg_catalog.pg_settings)",
		"SELECT * FROM information_schema.tables",
		"SELECT * FROM duckdb_tables",
		"SELECT * FROM main.sqlite_master",
		"SELECT * FROM system.main.logs",
		"SELECT * FROM other_table",
		"WITH x AS (SELECT * FROM pg_settings) SELECT * FROM x",
		"SELECT * FROM pg_settings, (WITH pg_settings AS (SELECT 1) SELECT * FROM pg_settings) AS shadow",
	} {
		assert.ErrorContains(t, segments.ParsesAsSingleSelect(db, statement, "logs"), "query reads", statement)
	}
	for _, statement := range []string{
		"SELECT * FROM json_execute_serialized_sql('x')",
		"SELECT * FROM logs, duckdb_settings() AS d",
		"SELECT (SELECT current_setting('temp_directory')) FROM logs",
	} {
		assert.ErrorContains(t, segments.ParsesAsSingleSelect(db, statement, "logs"), "disallowed function",
			statement)
	}
}

func Test_ParsesAsSingleSelect_OrdinarySelects_AreAccepted(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	for _, statement := range []string{
		"SELECT * FROM LOGS",
		"SELECT * FROM main.logs",
		"SELECT l.level FROM logs l JOIN (SELECT level FROM logs) r ON l.level = r.level",
		"WITH errors AS (SELECT * FROM logs WHERE level = 'error') SELECT count(*) FROM errors",
		"WITH a AS (SELECT * FROM logs), b AS (SELECT * FROM a) SELECT * FROM b WHERE level IN (SELECT level FROM a)",
		"SELECT * FROM range(10)",
		"SELECT unnest([1, 2]) AS n",
		"SELECT time_bucket(INTERVAL '5 minutes', timestamp) AS t, count(*) FROM logs GROUP BY t",
	} {
		assert.NoError(t, segments.ParsesAsSingleSelect(db, statement, "logs"), statement)
	}
}

func Test_ValidateSingleStatementSelect_SerializedStatementFunction_Rejected(t *testing.T) {
	_, err := segments.ValidateSingleStatementSelect("SELECT * FROM json_execute_serialized_sql('{}')")
	assert.ErrorContains(t, err, "disallowed function")
}

func Test_ValidateSingleStatementSelect_BlockCommentMarkersInsideStringLiteral_NotRejected(t *testing.T) {
	stmt, err := segments.ValidateSingleStatementSelect(
		`SELECT * FROM logs WHERE message = '/* not a comment */'`,
	)
	require.NoError(t, err)
	assert.Equal(t, `SELECT * FROM logs WHERE message = '/* not a comment */'`, stmt)
}

func Test_ValidateSingleStatementSelect_ServerStateOrFileFunction_Rejected(t *testing.T) {
	for _, query := range []string{
		"SELECT * FROM duckdb_settings()",
		"SELECT * FROM main.duckdb_secrets ()",
		`SELECT * FROM "duckdb_settings"()`,
		"SELECT current_setting('secret_directory')",
		"SELECT * FROM which_secret('s3://b/k', 's3')",
		"SELECT getenv('HOME')",
		"SELECT * FROM pragma_database_list()",
		"SELECT * FROM read_text('/etc/hosts')",
		"SELECT * FROM parquet_metadata('/tmp/x.parquet')",
		"SELECT * FROM query('SELECT * FROM duckdb_settings()')",
		"SELECT * FROM QUERY_TABLE('logs')",
	} {
		_, err := segments.ValidateSingleStatementSelect(query)
		assert.ErrorContains(t, err, "disallowed function", query)
	}
}

func Test_ValidateSingleStatementSelect_FunctionNamesAsDataOrColumns_Accepted(t *testing.T) {
	for _, query := range []string{
		"SELECT count(*) FROM logs WHERE message LIKE '%duckdb_settings()%'",
		"SELECT json_extract_string(fields, '$.query') AS query FROM logs",
		`SELECT "query" FROM logs`,
		"SELECT read_count, glob_pattern FROM logs",
	} {
		_, err := segments.ValidateSingleStatementSelect(query)
		assert.NoError(t, err, query)
	}
}

// DuckDB reads Unicode spaces as plain ones; the ASCII-only scans did not.
func Test_ValidateSingleStatementSelect_NonASCIISpaceOrControlOutsideQuotes_Rejected(t *testing.T) {
	for _, query := range []string{
		"SELECT current_setting\u3000('temp_directory')",
		"SELECT current_setting\u00a0('temp_directory')",
		"SELECT\u2003* FROM logs",
		"SELECT * FROM logs\u200b",
		"SELECT current_setting\v('temp_directory')",
		"SELECT * FROM logs WHERE level = 'error'\u0000",
	} {
		_, err := segments.ValidateSingleStatementSelect(query)
		assert.ErrorContains(t, err, "only allowed inside quotes", "%q", query)
	}
}

func Test_ValidateSingleStatementSelect_NonASCIIInQuotesOrAsLetters_Accepted(t *testing.T) {
	for _, query := range []string{
		"SELECT * FROM logs WHERE message = 'caf\u00e9\u3000\u00a0 ok'",
		`SELECT level AS "r\u00e9sum\u00e9\u3000" FROM logs`,
		"SELECT level AS r\u00e9sum\u00e9 FROM logs",
		"SELECT\tlevel\r\nFROM logs",
	} {
		_, err := segments.ValidateSingleStatementSelect(query)
		assert.NoError(t, err, "%q", query)
	}
}

// DuckDB's parse tree drops a named window that no OVER uses.
func Test_ParsesAsSingleSelect_WindowClauseReadingOtherTables_IsRefused(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	for _, statement := range []string{
		"SELECT * FROM logs WINDOW w AS (ORDER BY (SELECT count(*) FROM pg_settings)) LIMIT 1",
		"SELECT * FROM logs WINDOW w AS (ORDER BY (SELECT count(*) FROM nonexistent_tbl)) LIMIT 1",
		"SELECT * FROM logs window ok AS (ORDER BY level), w AS (PARTITION BY (SELECT 1 FROM duckdb_tables))",
		`SELECT * FROM logs WINDOW "w)" AS (ORDER BY (SELECT count(*) FROM pg_settings WHERE name = ')'))`,
		"SELECT (SELECT 1 FROM logs WINDOW w AS (ORDER BY (SELECT 1 FROM pg_settings))) FROM logs",
		"SELECT count(*) OVER w2 FROM logs WINDOW w AS (ORDER BY (SELECT count(*) FROM pg_settings)), w2 AS (w) LIMIT 1",
	} {
		assert.ErrorContains(t, segments.ParsesAsSingleSelect(db, statement, "logs"), "query reads", statement)
	}
	assert.ErrorContains(t, segments.ParsesAsSingleSelect(db,
		"SELECT * FROM logs WINDOW w AS (ORDER BY (SELECT current_setting('temp_directory')))", "logs"),
		"disallowed function")
}

func Test_ParsesAsSingleSelect_WindowClauses_AreAccepted(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	for _, statement := range []string{
		"SELECT count(*) OVER w FROM logs WINDOW w AS (PARTITION BY level ORDER BY timestamp)",
		"SELECT count(*) OVER w2 FROM logs WINDOW w AS (PARTITION BY level), w2 AS (w ORDER BY timestamp)",
		"WITH e AS (SELECT * FROM logs) SELECT count(*) OVER w FROM e WINDOW w AS (ORDER BY (SELECT max(level) FROM e))",
		"SELECT * FROM logs WHERE message = 'WINDOW w AS (SELECT 1 FROM pg_settings)'",
		`SELECT "window" FROM logs`,
	} {
		assert.NoError(t, segments.ParsesAsSingleSelect(db, statement, "logs"), statement)
	}
}

func Test_LockSandbox_ExtensionsAndSettings_StayOff(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	require.NoError(t, segments.LockSandbox(t.Context(), db))

	for _, setting := range []string{"autoload_known_extensions", "autoinstall_known_extensions", "enable_external_access"} {
		var value string
		require.NoError(t, db.QueryRow("SELECT current_setting('"+setting+"')::VARCHAR").Scan(&value))
		assert.Equal(t, "false", value, setting)
	}
	_, err = db.Exec("SET autoload_known_extensions = true")
	assert.Error(t, err, "configuration is locked")
	var n int
	require.NoError(t, db.QueryRow("SELECT json_extract('{\"a\": 2}', '$.a')::INT").Scan(&n), "built-in json still works")
	assert.Equal(t, 2, n)
}

// histogram is a table macro, not a known-bad name: only the allowlist stops
// it reading a catalog view.
func Test_ParsesAsSingleSelect_TableFunctionOutsideAllowlist_IsRefused(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	refused := []string{
		"SELECT * FROM histogram('pg_settings', name)",
		"SELECT * FROM logs WHERE level IN (SELECT bin FROM histogram('pg_settings', name))",
		"SELECT * FROM summary((SELECT 1))",
	}
	for _, query := range refused {
		assert.Error(t, segments.ParsesAsSingleSelect(db, query, "logs"), query)
	}
	allowed := []string{
		"SELECT * FROM range(3)",
		"SELECT * FROM logs, unnest([1, 2]) AS u(x)",
	}
	for _, query := range allowed {
		assert.NoError(t, segments.ParsesAsSingleSelect(db, query, "logs"), query)
	}
}

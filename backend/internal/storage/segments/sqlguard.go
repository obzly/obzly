// Package segments (this file) validates user-written SQL before it runs
// against a project-scoped TEMP TABLE the server materializes. Layers:
//  1. Exactly one statement: DuckDB's Go driver runs every ;-separated
//     statement in one call ("SELECT 1; DROP TABLE logs" drops the table).
//     A quote-aware scanner splits on top-level ';'; one trailing ';' is
//     trimmed.
//  2. Must be a SELECT, or a WITH (CTEs) ending in one.
//  3. A keyword blocklist (PRAGMA, SET, ATTACH, COPY, ...) and a function
//     blocklist (settings, secrets, files, query()) as defense in depth.
//  4. The caller runs it with enable_external_access=false (blocks file
//     reads, ATTACH, COPY TO), then lock_configuration=true so no SET can
//     raise memory_limit or the spill cap.
//  5. The caller has DuckDB's own parser confirm a single SELECT
//     (ParsesAsSingleSelect), so a scanner gap can't pass a second
//     statement, that reads only the tables it names (and its own CTEs):
//     catalog views such as pg_settings or information_schema are plain
//     table names that read the handle's settings (the spill path), and
//     the parse tree also catches blocked functions however they are
//     spelled.
//
// The scanner knows only '...' strings and "..." identifiers. DuckDB also
// lexes E'...' and $$...$$ / $tag$...$tag$ strings, which end elsewhere, so
// those forms, unterminated quotes and comments are refused, not parsed.
package segments

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// blockedKeywords are matched as whole words, case-insensitively. A SELECT-only
// query never needs them, so this stays a strict blocklist.
var blockedKeywords = []string{
	"pragma", "attach", "detach", "copy", "export", "import",
	"install", "load", "call", "create", "insert", "update", "delete",
	"drop", "alter", "execute", "prepare", "vacuum", "checkpoint",
	"set", "reset", "grant", "revoke",
}

var blockedKeywordPattern = regexp.MustCompile(
	`(?i)\b(` + strings.Join(blockedKeywords, "|") + `)\b`,
)

// blockedFunctionPattern matches calls of functions that read server state
// (settings, secrets, temp files) or files instead of the logs table, quoted
// or not. query() and query_table() would run a string as SQL, past both scans.
var blockedFunctionPattern = regexp.MustCompile(`(?i)(?:^|[^\w"])"?(` + blockedFunctionNames + `)"?\s*\(`)

// blockedFunctionNames: json_execute_serialized_sql runs a serialized
// statement held in a string, which the scan blanks out.
const blockedFunctionNames = `duckdb_\w+|pragma_\w+|current_setting|which_secret|getenv|read_\w+|glob|` +
	`parquet_\w+|sniff_csv|query|query_table|json_execute_serialized_sql`

var blockedFunctionName = regexp.MustCompile(`(?i)^(?:` + blockedFunctionNames + `)$`)

var errNotSelect = errors.New("query must be a single SELECT statement")

var errNotSelectStart = errors.New("query must start with SELECT or WITH")

// selectStart: a CTE query is still one SELECT; DuckDB's parser
// (ParsesAsSingleSelect) confirms what follows the WITH.
var selectStart = regexp.MustCompile(`(?i)^(select|with)\b`)

// scannedStatement is one ';'-separated statement, plus a copy with every
// quoted string and identifier blanked out for the keyword scan, and one
// with only '...' strings blanked for the function scan.
type scannedStatement struct {
	text     string
	redacted string
	code     string
}

// ValidateSingleStatementSelect checks sqlText is exactly one SELECT (CTEs
// allowed) with no blockedKeywords and returns the trimmed statement, ready
// to execute.
func ValidateSingleStatementSelect(sqlText string) (string, error) {
	statements, err := scanStatements(sqlText)
	if err != nil {
		return "", err
	}

	nonEmpty := make([]scannedStatement, 0, len(statements))
	for _, stmt := range statements {
		if strings.TrimSpace(stmt.text) != "" {
			nonEmpty = append(nonEmpty, stmt)
		}
	}

	if len(nonEmpty) == 0 {
		return "", errors.New("query is empty")
	}
	if len(nonEmpty) > 1 {
		return "", errors.New("only a single SQL statement is allowed (remove any ';' inside the query)")
	}

	statement := strings.TrimSpace(nonEmpty[0].text)

	if !selectStart.MatchString(statement) {
		return "", errNotSelectStart
	}

	// Scan the redacted copy so string literals like 'delete the cache' don't
	// trip the blocklist.
	if match := blockedKeywordPattern.FindString(nonEmpty[0].redacted); match != "" {
		return "", fmt.Errorf("query contains a disallowed keyword %q", match)
	}
	if match := blockedFunctionPattern.FindStringSubmatch(nonEmpty[0].code); match != nil {
		return "", fmt.Errorf("query calls a disallowed function %q", match[1])
	}

	return statement, nil
}

// ParsesAsSingleSelect has DuckDB's own parser confirm statement is exactly
// one SELECT that reads no relation but tables (case-insensitive) and its
// own CTEs, and calls no blocked function. json_serialize_sql only parses;
// nothing runs.
func ParsesAsSingleSelect(db *sql.DB, statement string, tables ...string) error {
	var serialized string
	if err := db.QueryRow("SELECT json_serialize_sql(?::VARCHAR)::VARCHAR", statement).Scan(&serialized); err != nil {
		return fmt.Errorf("failed to parse query: %w", err)
	}
	var parsed struct {
		Error        bool              `json:"error"`
		ErrorMessage string            `json:"error_message"`
		Statements   []json.RawMessage `json:"statements"`
	}
	if err := json.Unmarshal([]byte(serialized), &parsed); err != nil {
		return fmt.Errorf("failed to parse query: %w", err)
	}
	if parsed.Error {
		if strings.Contains(parsed.ErrorMessage, "Only SELECT") {
			return errNotSelect
		}
		return fmt.Errorf("query does not parse: %s", parsed.ErrorMessage)
	}
	if len(parsed.Statements) != 1 {
		return errNotSelect
	}
	var tree any
	if err := json.Unmarshal(parsed.Statements[0], &tree); err != nil {
		return fmt.Errorf("failed to parse query: %w", err)
	}
	return checkReferences(tree, tables)
}

// checkReferences walks a serialized parse tree: every BASE_TABLE must be
// one of tables or a CTE in scope (in no schema but main or temp), and no
// function may match blockedFunctionName. A CTE is in scope only inside the
// query that defines it, so one in a subquery can't make the same name
// elsewhere (pg_settings) pass.
func checkReferences(tree any, tables []string) error {
	allowed := map[string]bool{}
	for _, table := range tables {
		allowed[strings.ToLower(table)] = true
	}
	return walkReferences(tree, allowed)
}

func walkReferences(node any, visible map[string]bool) error {
	switch typed := node.(type) {
	case map[string]any:
		if names := cteNames(typed); len(names) > 0 {
			visible = maps.Clone(visible)
			for _, name := range names {
				visible[name] = true
			}
		}
		if name, ok := typed["function_name"].(string); ok && blockedFunctionName.MatchString(name) {
			return fmt.Errorf("query calls a disallowed function %q", name)
		}
		if typed["type"] == "BASE_TABLE" {
			if err := checkTable(typed, visible); err != nil {
				return err
			}
		}
		for _, child := range typed {
			if err := walkReferences(child, visible); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range typed {
			if err := walkReferences(child, visible); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkTable(table map[string]any, allowed map[string]bool) error {
	name, _ := table["table_name"].(string)
	schema, _ := table["schema_name"].(string)
	catalog, _ := table["catalog_name"].(string)
	schema = strings.ToLower(schema)
	inOwnSchema := schema == "" || schema == "main" || schema == "temp"
	if inOwnSchema && (catalog == "" || strings.EqualFold(catalog, "temp")) && allowed[strings.ToLower(name)] {
		return nil
	}
	qualified := name
	if schema != "" {
		qualified = schema + "." + name
	}
	return fmt.Errorf("query reads %q: only %s can be queried", qualified, allowedList(allowed))
}

// cteNames are the CTEs a query node defines (cte_map.map[].key).
func cteNames(node map[string]any) []string {
	cteMap, ok := node["cte_map"].(map[string]any)
	if !ok {
		return nil
	}
	entries, _ := cteMap["map"].([]any)
	var names []string
	for _, entry := range entries {
		if pair, ok := entry.(map[string]any); ok {
			if key, ok := pair["key"].(string); ok {
				names = append(names, strings.ToLower(key))
			}
		}
	}
	return names
}

func allowedList(allowed map[string]bool) string {
	names := make([]string, 0, len(allowed))
	for name := range allowed {
		names = append(names, name)
	}
	if len(names) == 0 {
		return "no tables"
	}
	slices.Sort(names)
	return "table " + strings.Join(names, ", ")
}

// scanStatements splits sqlText on top-level ';' (outside '...' and "...";
// a doubled quote is an escaped one) and refuses whatever this scanner
// could disagree with DuckDB about: comments, '$' (dollar-quoted strings,
// parameters), E'...' escape strings and an unterminated quote.
func scanStatements(sqlText string) ([]scannedStatement, error) {
	var statements []scannedStatement
	var text, redacted, code strings.Builder

	runes := []rune(sqlText)
	var quote rune

	for i := 0; i < len(runes); i++ {
		c := runes[i]

		if quote != 0 {
			text.WriteRune(c)
			switch {
			case c != quote:
				redacted.WriteRune(' ')
				if quote == '"' {
					code.WriteRune(c)
				} else {
					code.WriteRune(' ')
				}
			case i+1 < len(runes) && runes[i+1] == quote:
				text.WriteRune(runes[i+1])
				redacted.WriteString("  ")
				code.WriteString("  ")
				i++
			default:
				quote = 0
				redacted.WriteRune(c)
				code.WriteRune(c)
			}
			continue
		}

		switch {
		case c == '\'' && startsEscapeString(runes, i):
			return nil, errors.New("escape strings (E'...') are not allowed in this query: use a plain '...' string")
		case c == '\'' || c == '"':
			quote = c
		case c == '$':
			return nil, errors.New("'$' is only allowed inside a quoted string in this query")
		case c == '-' && i+1 < len(runes) && runes[i+1] == '-',
			c == '/' && i+1 < len(runes) && runes[i+1] == '*':
			return nil, errors.New("comments (-- or /* */) are not allowed in this query")
		case c == ';':
			statements = append(statements, scannedStatement{text.String(), redacted.String(), code.String()})
			text.Reset()
			redacted.Reset()
			code.Reset()
			continue
		}
		text.WriteRune(c)
		redacted.WriteRune(c)
		code.WriteRune(c)
	}

	if quote != 0 {
		return nil, errors.New("query has an unterminated quote")
	}
	if strings.TrimSpace(text.String()) != "" || len(statements) == 0 {
		statements = append(statements, scannedStatement{text.String(), redacted.String(), code.String()})
	}

	return statements, nil
}

// startsEscapeString reports whether the quote at runes[i] opens an E'...'
// string: an E that is a token of its own or ends a number ("1e'x'" lexes
// as 1 then E'x'), not the end of an identifier as in DATE'2026-01-01'.
func startsEscapeString(runes []rune, i int) bool {
	if i == 0 || (runes[i-1] != 'e' && runes[i-1] != 'E') {
		return false
	}
	start := i - 1
	for start > 0 && isIdentifierRune(runes[start-1]) {
		start--
	}
	return start == i-1 || unicode.IsDigit(runes[start])
}

func isIdentifierRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

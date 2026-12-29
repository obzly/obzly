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
// Outside quotes only printable ASCII, ASCII whitespace and non-ASCII
// letters and digits are allowed: DuckDB turns Unicode spaces into plain
// ones, which the ASCII-only scans would not see as a separator.
//
// DuckDB's parser drops a named window no OVER uses, so ParsesAsSingleSelect
// also parses each WINDOW clause on its own (checkWindowClauses).
package segments

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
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

// AllowedTableFunctions are the only table functions user SQL may call. A
// blocklist alone misses table macros such as histogram('pg_settings', name),
// which reads a catalog view.
var AllowedTableFunctions = map[string]bool{
	"range": true, "generate_series": true, "unnest": true, "json_each": true, "json_tree": true,
	"repeat": true, "repeat_row": true, "pg_timezone_names": true, "icu_calendar_names": true,
}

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
// own CTEs, calls no blocked function and makes no huge value
// (checkMadeSizes). json_serialize_sql only parses;
// nothing runs.
func ParsesAsSingleSelect(db *sql.DB, statement string, tables ...string) error {
	var serialized string
	if err := db.QueryRow("SELECT json_serialize_sql(?::VARCHAR)::VARCHAR", statement).Scan(&serialized); err != nil {
		return fmt.Errorf("failed to parse query: %w", err)
	}
	if serialized == "" {
		// DuckDB cuts a long token by bytes; one cut inside a character leaves no JSON.
		return parseError(statement, "syntax error at or near a long text", "")
	}
	var parsed struct {
		Error        bool              `json:"error"`
		ErrorMessage string            `json:"error_message"`
		Position     string            `json:"position"`
		Statements   []json.RawMessage `json:"statements"`
	}
	if err := json.Unmarshal([]byte(serialized), &parsed); err != nil {
		return fmt.Errorf("failed to parse query: %w", err)
	}
	if parsed.Error {
		if strings.Contains(parsed.ErrorMessage, "Only SELECT") {
			return errNotSelect
		}
		return parseError(statement, parsed.ErrorMessage, parsed.Position)
	}
	if len(parsed.Statements) != 1 {
		return errNotSelect
	}
	var tree any
	if err := json.Unmarshal(parsed.Statements[0], &tree); err != nil {
		return fmt.Errorf("failed to parse query: %w", err)
	}
	if err := checkReferences(tree, tables); err != nil {
		return err
	}
	if err := checkMadeSizes(tree); err != nil {
		return err
	}
	return checkWindowClauses(db, statement, append(slices.Clone(tables), allCTENames(tree)...))
}

const (
	// maxParserMessage caps DuckDB's parser message, which quotes a token of any length.
	maxParserMessage = 200
	// excerptBefore and excerptAfter are the characters of the statement shown
	// around a syntax error.
	excerptBefore = 50
	excerptAfter  = 30
)

// parseError is DuckDB's parser message as its other errors read, with where
// in statement it points. "Parser Error" also has the logger cut what follows.
// position (characters from the start) may be missing.
func parseError(statement, message, position string) error {
	if runes := []rune(message); len(runes) > maxParserMessage {
		message = string(runes[:maxParserMessage]) + "..."
	}
	text, hint := "Parser Error: "+message, ""
	if strings.Contains(message, "syntax error at or near") {
		hint = " - put double quotes around a name that is an SQL keyword"
	}
	runes := []rune(statement)
	at, err := strconv.Atoi(position)
	if err != nil || at < 0 || at > len(runes) {
		return errors.New(text + hint)
	}

	lineStart, lineEnd, line := 0, len(runes), 1
	for i, r := range runes {
		if r != '\n' {
			continue
		}
		if i >= at {
			lineEnd = i
			break
		}
		lineStart, line = i+1, line+1
	}
	start, end := max(lineStart, at-excerptBefore), min(lineEnd, at+excerptAfter)
	prefix, before, after := fmt.Sprintf("LINE %d: ", line), "", ""
	if start > lineStart {
		before = "..."
	}
	if end < lineEnd {
		after = "..."
	}
	// A tab would move the caret.
	shown := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, string(runes[start:end]))
	return fmt.Errorf("%s (line %d, column %d)%s\n\n%s%s\n%s^", text, line, at-lineStart+1, hint,
		prefix, before+shown+after, strings.Repeat(" ", len(prefix)+len(before)+at-start))
}

// SandboxStatements lock a DuckDB handle that runs user SQL, once its
// tables are loaded: no file or network access, no extension loaded or
// installed on demand, and no later SET. lock_configuration goes last.
var SandboxStatements = []string{
	"SET autoinstall_known_extensions = false",
	"SET autoload_known_extensions = false",
	"SET enable_external_access = false",
	"SET lock_configuration = true",
}

// LockSandbox runs SandboxStatements on db.
func LockSandbox(ctx context.Context, db *sql.DB) error {
	for _, statement := range SandboxStatements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("failed to sandbox the query handle (%s): %w", statement, err)
		}
	}
	return nil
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
		if typed["type"] == "TABLE_FUNCTION" {
			function, _ := typed["function"].(map[string]any)
			name, _ := function["function_name"].(string)
			if !AllowedTableFunctions[strings.ToLower(name)] {
				return fmt.Errorf("query calls a disallowed function %q", name)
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

// allCTENames are the CTEs defined anywhere in tree.
func allCTENames(node any) []string {
	var names []string
	switch typed := node.(type) {
	case map[string]any:
		names = append(names, cteNames(typed)...)
		for _, child := range typed {
			names = append(names, allCTENames(child)...)
		}
	case []any:
		for _, child := range typed {
			names = append(names, allCTENames(child)...)
		}
	}
	return names
}

// windowClause is one WINDOW clause: its window names as written and the
// definitions' text ("w AS (...), w2 AS (w ...)").
type windowClause struct {
	names       []string
	definitions string
}

// checkWindowClauses parses every WINDOW clause of statement as a query that
// uses each of its windows, and checks that query like the statement itself:
// an unused window never runs, but its definition is still the user's SQL.
// visible holds the statement's tables and CTEs.
func checkWindowClauses(db *sql.DB, statement string, visible []string) error {
	clauses, err := windowClauses(statement)
	if err != nil {
		return err
	}
	for _, clause := range clauses {
		uses := make([]string, len(clause.names))
		for i, name := range clause.names {
			uses[i] = "count(*) OVER " + name
		}
		probe := "SELECT " + strings.Join(uses, ", ") + " WINDOW " + clause.definitions
		var serialized string
		if err := db.QueryRow("SELECT json_serialize_sql(?::VARCHAR)::VARCHAR", probe).Scan(&serialized); err != nil {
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
		if parsed.Error || len(parsed.Statements) != 1 {
			return fmt.Errorf("query has a WINDOW clause that does not parse on its own: %w",
				parseError("", parsed.ErrorMessage, ""))
		}
		var tree any
		if err := json.Unmarshal(parsed.Statements[0], &tree); err != nil {
			return fmt.Errorf("failed to parse query: %w", err)
		}
		if err := checkReferences(tree, visible); err != nil {
			return err
		}
	}
	return nil
}

// windowClauses finds each "WINDOW name AS (...)[, name AS (...)]" outside
// quotes. Parentheses are matched on the scan copy with strings and quoted
// identifiers blanked, so a ')' inside a string can't end a definition.
func windowClauses(statement string) ([]windowClause, error) {
	statements, err := scanStatements(statement)
	if err != nil {
		return nil, err
	}
	var clauses []windowClause
	for _, scanned := range statements {
		text, blank := []rune(scanned.text), []rune(scanned.redacted)
		for i := range blank {
			if !wordAt(blank, i, "window") {
				continue
			}
			start := i + len("window")
			end, names := windowDefinitions(text, blank, start)
			if len(names) > 0 {
				clauses = append(clauses, windowClause{names, string(text[start:end])})
			}
		}
	}
	return clauses, nil
}

// windowDefinitions reads "name AS (...)" definitions from i on; it returns
// where they end and the names read.
func windowDefinitions(text, blank []rune, i int) (int, []string) {
	var names []string
	end := i
	for {
		j := skipSpaces(blank, i)
		nameEnd := identifierEnd(blank, j)
		if nameEnd == j {
			return end, names
		}
		k := skipSpaces(blank, nameEnd)
		if !wordAt(blank, k, "as") {
			return end, names
		}
		k = skipSpaces(blank, k+len("as"))
		if k >= len(blank) || blank[k] != '(' {
			return end, names
		}
		closing := matchingParen(blank, k)
		if closing < 0 {
			return end, names
		}
		names = append(names, string(text[j:nameEnd]))
		end = closing + 1
		next := skipSpaces(blank, end)
		if next >= len(blank) || blank[next] != ',' {
			return end, names
		}
		i = next + 1
	}
}

// wordAt: word (lowercase) starts at runes[i] as a whole, case-insensitive
// token outside quotes.
func wordAt(runes []rune, i int, word string) bool {
	if i < 0 || i+len(word) > len(runes) {
		return false
	}
	if i > 0 && (isIdentifierRune(runes[i-1]) || runes[i-1] == '"') {
		return false
	}
	if !strings.EqualFold(string(runes[i:i+len(word)]), word) {
		return false
	}
	return i+len(word) == len(runes) || !isIdentifierRune(runes[i+len(word)])
}

func skipSpaces(runes []rune, i int) int {
	for i < len(runes) && unicode.IsSpace(runes[i]) {
		i++
	}
	return i
}

// identifierEnd is where a plain or "quoted" identifier at runes[i] ends
// (i when there is none).
func identifierEnd(runes []rune, i int) int {
	if i >= len(runes) {
		return i
	}
	if runes[i] == '"' {
		for j := i + 1; j < len(runes); j++ {
			if runes[j] == '"' {
				return j + 1
			}
		}
		return i
	}
	j := i
	for j < len(runes) && isIdentifierRune(runes[j]) {
		j++
	}
	return j
}

func matchingParen(runes []rune, open int) int {
	depth := 0
	for i := open; i < len(runes); i++ {
		switch runes[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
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
		case c > unicode.MaxASCII && !unicode.IsLetter(c) && !unicode.IsDigit(c),
			unicode.IsControl(c) && !strings.ContainsRune("\t\n\r\f", c):
			return nil, fmt.Errorf("the character %U is only allowed inside quotes in this query", c)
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

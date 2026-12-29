package logs_querier

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"obzly/internal/query"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"

	duckdb "github.com/marcboeker/go-duckdb/v2"
)

// statementErrorTypes: DuckDB errors about the statement as written. Their
// text names what the statement names, never a stored value (but see
// jsonPathError).
var statementErrorTypes = map[duckdb.ErrorType]bool{
	duckdb.ErrorTypeBinder: true, duckdb.ErrorTypeCatalog: true, duckdb.ErrorTypeParser: true,
	duckdb.ErrorTypeSyntax: true, duckdb.ErrorTypePermission: true,
	duckdb.ErrorTypeParameterNotResolved: true, duckdb.ErrorTypeParameterNotAllowed: true,
}

// valueErrorTypes: the user's mistake too, but the text can quote stored
// data anywhere (SQL's error(message) is nothing else).
var valueErrorTypes = map[duckdb.ErrorType]bool{
	duckdb.ErrorTypeConversion: true, duckdb.ErrorTypeInvalidInput: true, duckdb.ErrorTypeOutOfRange: true,
	duckdb.ErrorTypeMismatchType: true, duckdb.ErrorTypeDivideByZero: true, duckdb.ErrorTypeInvalidType: true,
	duckdb.ErrorTypeNotImplemented: true,
}

const (
	// maxSQLErrorBytes caps the DuckDB text an invalid query answers with,
	// and the statement excerpt after it.
	maxSQLErrorBytes = 500

	// malformedJSONHint: a JSON function was given a value that isn't JSON,
	// most often a plain-text message.
	malformedJSONHint = " (a value given to a JSON function isn't JSON - message is often plain text: " +
		"keep those rows out with json_valid(message), or read it as TRY_CAST(message AS JSON))"
	customFieldHint = " - custom fields are read with json_extract_string(fields, '$.name')"
	jsonArrowHint   = " - put a JSON read after AND, OR or NOT in parentheses: (fields->>'name') = 'value'"
	tryCastHint     = " - use TRY_CAST(... AS type): it gives NULL for a value that doesn't convert"

	// A wrong text in the statement isn't helped by TRY_CAST: comparing with
	// its NULL keeps no row, which reads as "no logs".
	literalHint     = " - correct it there: TRY_CAST would only make it NULL"
	timeLiteralHint = " - if it is a time, write it like '2026-01-31 10:00:00', " +
		"or as now() AT TIME ZONE 'UTC' - INTERVAL 1 HOUR"

	// jsonPathError is a Binder error json_each and json_tree also raise while
	// reading rows, about a path built from a stored value.
	jsonPathError = "Binder Error: JSON path error"
)

var (
	errorKind = regexp.MustCompile(`^([A-Z][A-Za-z ]{0,40} Error): `)
	// statementExcerpt is the "LINE 1: ..." and caret DuckDB ends an error with.
	statementExcerpt = regexp.MustCompile(`^\n\nLINE \d+: ([^\n]*)\n *\^\s*$`)
	unknownColumn    = regexp.MustCompile(
		`Referenced column ".*" not found|does not have a column named|Referenced table ".*" not found`)
	bareJSONArrow = regexp.MustCompile(`(?i)\b(?:and|or|not)\s+[\w".]+\s*->`)
	sourceColumn  = regexp.MustCompile(`(?s)^(.*) when casting from source column (.+)$`)
	// castTarget lists the types: any other word could be part of the value.
	castTarget = regexp.MustCompile(
		`(?s).*\b(?:to|type) (BOOL|U?INT(?:8|16|32|64|128)|FLOAT|DOUBLE|DECIMAL|INTERVAL)\b`)
	dateTarget = regexp.MustCompile(`^(?:invalid )?(timestamp|date|time) field (?:format|value out of range)`)
	// failedText is the text a conversion error quotes.
	failedText = regexp.MustCompile(`(?s)^(?:Could not convert string '(.*)' to |` +
		`(?:invalid )?(?:timestamp|date|time) field (?:format|value out of range): "(.*)")`)
	typedLiteral    = regexp.MustCompile(`(?i)\b(?:TIMESTAMP\w*|DATE|TIME\w*|ZONE)\s*$`)
	castOpening     = regexp.MustCompile(`(?i)^CAST\s*\(\s*`)
	jsonPathPlace   = regexp.MustCompile(`(?s)JSON path error near '(.+)'$`)
	unsupportedType = regexp.MustCompile(`unsupported data type: ([A-Z]+): index`)
)

// valueErrorPhrases are the fixed parts of DuckDB's value errors worth
// showing; the rest of such an error is dropped.
var valueErrorPhrases = []string{
	"must be a constant", "requires a constant",
	"Overflow in multiplication", "Overflow in addition", "Overflow in subtraction",
	"cannot take logarithm", "cannot take square root", "Date out of range",
	"Failed to parse format specifier", "Could not parse string", "invalid format string", "Invalid type specifier",
	"More than one row returned by a subquery used as an expression", "Map keys must be unique",
	"JSON path error", "Unknown TimeZone", "Cannot create a string of size",
	"invalid perl operator", "missing )", "missing ]", "invalid escape sequence", "no argument for repetition operator",
}

// UserSQLError tells a mistake in the user's SQL ("invalid query", 400) and a
// query that ran out of memory (422) from a failure of ours (500). What it
// says about a mistake holds the statement's own text and no stored value.
// hasFields: the table read has the "fields" column.
func UserSQLError(statement string, err error, hasFields bool) error {
	var duckErr *duckdb.Error
	if !errors.As(err, &duckErr) || !statementErrorTypes[duckErr.Type] && !valueErrorTypes[duckErr.Type] {
		if wrapped := outOfMemoryError(err); wrapped != err {
			return wrapped
		}
		if text := driverRefusal(err); duckErr == nil && text != "" {
			return errors.New("invalid query: " + text)
		}
		return fmt.Errorf("query execution failed: %w", err)
	}

	text, excerpt := splitExcerpt(duckErr.Msg, statement)
	hint := ""
	switch {
	case valueErrorTypes[duckErr.Type], strings.HasPrefix(text, jsonPathError):
		text, hint = valueErrorText(text, statement, excerpt)
	case strings.Contains(text, "No function matches"):
		text, _, _ = strings.Cut(text, "\n") // a list of every overload follows
	case hasFields && unknownColumn.MatchString(text):
		hint = customFieldHint
	}
	if len(text) > maxSQLErrorBytes {
		text = cutUTF8(text, maxSQLErrorBytes) + "..."
	}
	return errors.New("invalid query: " + text + hint + excerpt)
}

// errMapKeyType reads as the driver's own refusal, for driverRefusal.
var errMapKeyType = errors.New("MAP key type not supported")

// driverRefusal explains what the Go driver, not DuckDB, refuses in a
// statement ("" for any other error).
func driverRefusal(err error) string {
	const castIt = ", which can't be returned: cast it to VARCHAR"
	text := err.Error()
	switch {
	case strings.Contains(text, "incorrect argument count for command"):
		return "parameters (?) aren't supported: write the values in the statement"
	case strings.Contains(text, "MAP key type not supported"):
		return "a result column is a MAP with keys that aren't plain values" + castIt
	case strings.HasSuffix(text, "API error: empty name"):
		return "a result column is a struct without field names, which can't be returned: " +
			"name them ({'a': 1}) or cast it to VARCHAR"
	case strings.Contains(text, "unsupported data type: "):
		if match := unsupportedType.FindStringSubmatch(text); match != nil && match[1] != "INVALID" {
			return "a result column has type " + match[1] + castIt
		}
		return "a result column has a type" + castIt
	}
	return ""
}

// splitExcerpt cuts the statement excerpt off a DuckDB error. A stored value
// can look like one, so it is kept only when statement holds its text.
func splitExcerpt(message, statement string) (text, excerpt string) {
	start := strings.LastIndex(message, "\n\nLINE ")
	if start < 0 {
		return strings.TrimSpace(message), ""
	}
	match := statementExcerpt.FindStringSubmatch(message[start:])
	if match == nil {
		return strings.TrimSpace(message), ""
	}
	text = strings.TrimSpace(message[:start])
	shown := strings.TrimSuffix(strings.TrimPrefix(match[1], "..."), "...")
	if len(match[0]) > maxSQLErrorBytes || !strings.Contains(statement, shown) {
		return text, ""
	}
	return text, match[0]
}

// valueErrorText rebuilds a value error from fixed phrases and names the
// statement itself holds.
func valueErrorText(message, statement, excerpt string) (text, hint string) {
	kind := "Invalid Input Error"
	if match := errorKind.FindStringSubmatch(message); match != nil {
		kind, message = match[1], message[len(match[0]):]
	}
	if strings.Contains(message, "Malformed JSON") {
		return kind + ": Malformed JSON", malformedJSONHint
	}

	column, inStatement := "", false
	if match := sourceColumn.FindStringSubmatch(message); match != nil {
		message = match[1]
		if strings.Contains(strings.ToLower(statement), strings.ToLower(match[2])) {
			column = " of column " + match[2]
		}
	} else {
		inStatement = isLiteral(message, statement, excerpt)
	}
	target := ""
	if match := dateTarget.FindStringSubmatch(message); match != nil {
		target = " to a " + match[1]
	} else if match := castTarget.FindStringSubmatch(message); match != nil {
		target = " to " + match[1]
	} else if strings.HasPrefix(message, "Failed to cast value to numerical") {
		target = " to a number"
	}
	if target != "" || column != "" {
		text = kind + ": Could not convert a value" + column + target
		if target == " to BOOL" && bareJSONArrow.MatchString(statement) {
			return text, jsonArrowHint
		}
		if !inStatement {
			return text, tryCastHint
		}
		text = kind + ": Could not convert a text written in the statement" + target
		switch target {
		case " to INT64", " to a timestamp", " to a date": // comparing with "timestamp" says INT64
			return text, timeLiteralHint
		}
		return text, literalHint
	}
	if match := jsonPathPlace.FindStringSubmatch(message); match != nil && strings.Contains(statement, match[1]) {
		return kind + ": " + match[0], ""
	}

	for _, phrase := range valueErrorPhrases {
		if strings.Contains(message, phrase) {
			return kind + ": " + phrase, ""
		}
	}
	return kind + ": a function was given a value it can't use", ""
}

// isLiteral tells whether the text a conversion error quotes is a literal of
// the statement at the place the error points to, not a stored value.
func isLiteral(message, statement, excerpt string) bool {
	match := failedText.FindStringSubmatch(message)
	if match == nil {
		return false
	}
	literal := "'" + strings.ReplaceAll(match[1]+match[2], "'", "''") + "'"
	place := statementExcerpt.FindStringSubmatchIndex(excerpt)
	if place == nil {
		// DuckDB gives no place for TIMESTAMP '...'.
		before, _, found := strings.Cut(statement, literal)
		return found && typedLiteral.MatchString(before)
	}
	shown := []rune(excerpt[place[2]:place[3]])
	// The caret's line is indented by "LINE 1: " too.
	at := strings.IndexByte(excerpt[place[3]+1:], '^') - (place[2] - len("\n\n"))
	if at < 0 || at > len(shown) {
		return false
	}
	before, after := string(shown[:at]), string(shown[at:])
	if strings.HasPrefix(after, "::") {
		return strings.HasSuffix(before, literal)
	}
	return strings.HasPrefix(castOpening.ReplaceAllString(after, ""), literal)
}

// checkBinds is the user's error for a statement naming an unknown column,
// table or function, found on an empty "logs" before any data is read. Any
// other error is left for the run itself.
func checkBinds(statement string) error {
	err := bindsWithAllColumns(statement)
	var duckErr *duckdb.Error
	if errors.As(err, &duckErr) &&
		(duckErr.Type == duckdb.ErrorTypeBinder || duckErr.Type == duckdb.ErrorTypeCatalog) {
		return UserSQLError(statement, err, true)
	}
	return nil
}

// checkSQLScanBudget refuses a user's window whose listed segments pass
// budget (0: none), naming a start that fits. A WHERE clause doesn't lower
// what is read, so filters aren't suggested.
func (q *LogQuerier) checkSQLScanBudget(records []*segments.SegmentRecord, to time.Time, budget int64) error {
	planned := plannedBytes(records)
	if budget <= 0 || planned <= budget {
		return nil
	}
	telemetry.QueryPlannedBytes.WithLabelValues(q.stream).Observe(float64(planned))
	telemetry.QueryRejected.WithLabelValues(q.stream, "scan_budget").Inc()
	advice := "narrow the time range"
	if from, ok := startWithinBudget(records, to, budget); ok {
		advice += ", for example start it at " + from.Format(time.RFC3339)
	}
	return &query.ScanBudgetError{Planned: planned, Budget: budget, Advice: advice}
}

// startWithinBudget is the earliest whole second from which the segments up
// to to fit budget; ok is false when not even the newest one does.
func startWithinBudget(records []*segments.SegmentRecord, to time.Time, budget int64) (from time.Time, ok bool) {
	newestFirst := slices.SortedFunc(slices.Values(records), func(a, b *segments.SegmentRecord) int {
		return cmp.Or(b.MaxTime.Compare(a.MaxTime), cmp.Compare(a.SizeBytes, b.SizeBytes))
	})
	var size int64
	for _, record := range newestFirst {
		size += record.SizeBytes
		if size > budget {
			// A window reads every segment that ends at its start or later.
			from = record.MaxTime.UTC().Truncate(time.Second).Add(time.Second)
			break
		}
	}
	return from, !from.IsZero() && from.Before(to) && !newestFirst[0].MaxTime.Before(from)
}

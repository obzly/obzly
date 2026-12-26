package logger

import (
	"log/slog"
	"regexp"
	"strings"
)

// DuckDB's errors about a value quote it, and about a statement quote the
// statement: what a project's logs hold and what its users search for. They
// reach the log through a dozen callers, also as text from another replica,
// so they are cut here. Whoever ran the query still gets the whole error.
var (
	// statementExcerpt follows any kind of error found while planning a query;
	// from another replica its line breaks are spaces.
	statementExcerpt = regexp.MustCompile(`\n\nLINE \d+:[^\n]*(\n *\^)?|  LINE \d+: [^\n]*`)
	// fileErrors name a damaged file, not what is in it.
	fileErrors = regexp.MustCompile(`\bInvalid Input Error: (No magic bytes found at end of file '[^'\n]*'|` +
		`File '[^'\n]*' too small to be a Parquet file)`)
	// valueErrors are about the data read; also what SQL's error() raises, whose
	// text is the query's own, and Catalog, which names what the statement
	// does without quotes, so only the kind is kept.
	valueErrors = regexp.MustCompile(
		`(?s)\b(Conversion|Invalid Input|Out of Range|Constraint|Catalog|Decimal|Divide by Zero|Mismatch Type|` +
			`Invalid type|Unknown Type|Object Size|Expression|Executor|Invalid) Error: .*`)
	// statementErrors keep their words up to the first thing quoted.
	statementErrors = regexp.MustCompile(
		`(?s)\b((?:Binder|Parser|Syntax|Not implemented|Permission|Parameter Not Resolved|` +
			`Parameter Not Allowed) Error: [^"'` + "`" + `\n:;(\[{0-9]{0,80}).*`)
)

const leftOut = "[left out: may quote stored data or the query]"

// withoutQueryText is text without what a failed query's error quotes.
func withoutQueryText(text string) string {
	if !strings.Contains(text, " Error: ") {
		return text
	}
	text = statementExcerpt.ReplaceAllString(text, " "+leftOut)
	text = fileErrors.ReplaceAllString(text, "Damaged file: $1")
	text = valueErrors.ReplaceAllString(text, "$1 Error "+leftOut)
	return statementErrors.ReplaceAllString(text, "${1}"+leftOut)
}

// cleanAttr is attr with withoutQueryText applied to a text or an error.
func cleanAttr(attr slog.Attr) slog.Attr {
	switch attr.Value.Kind() {
	case slog.KindString:
		attr.Value = slog.StringValue(withoutQueryText(attr.Value.String()))
	case slog.KindAny:
		if err, ok := attr.Value.Any().(error); ok && err != nil {
			attr.Value = slog.StringValue(withoutQueryText(errorText(err)))
		}
	default:
	}
	return attr
}

// errorText is err's text; a nil pointer in an error interface panics in
// Error, which slog recovers from only in its own formatting.
func errorText(err error) (text string) {
	defer func() {
		if recover() != nil {
			text = "<nil>"
		}
	}()
	return err.Error()
}

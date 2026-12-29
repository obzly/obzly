package logger

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Texts as DuckDB 1.4 writes them.
func Test_LoggedQueryErrors_DoNotQuoteStoredData(t *testing.T) {
	for name, test := range map[string]struct{ text, want string }{
		"a failed cast": {
			`Conversion Error: Could not convert string 'jo "x" secret@example.com' to INT32`, "Conversion Error",
		},
		"malformed JSON, over lines": {
			"Invalid Input Error: Malformed JSON at byte 0 of input: unexpected character.  Input: \"secret\nsecret\"",
			"Invalid Input Error",
		},
		"SQL's error()": {"Invalid Input Error: secret", "Invalid Input Error"},
		"from another replica": {
			`fragment failed on querier-1: 500: Conversion Error: Could not convert string "secret" to DOUBLE`,
			"fragment failed on querier-1: 500: Conversion Error",
		},
		"a missing column": {
			"Binder Error: Referenced column \"secret\" not found in FROM clause!\n\nLINE 1: SELECT secret",
			"Binder Error: Referenced column",
		},
		"a statement that doesn't parse": {
			`invalid query: Parser Error: syntax error at or near "secret"`, "Parser Error: syntax error at or near",
		},
		"a statement that doesn't parse, with its place": {
			"invalid query: Parser Error: syntax error at or near \"secret\" (line 1, column 8) - put double quotes " +
				"around a name\n\nLINE 1: SELECT secret\n               ^", "Parser Error: syntax error at or near",
		},
		"an unknown table": {`Catalog Error: Table with name secret does not exist!`, "Catalog Error"},
		"an unreadable file, with the statement": {
			"IO Error: No files found that match \"/data/b.parquet\"\n\nLINE 1: SELECT id FROM logs WHERE m = 'secret'\n" +
				"                       ^\nIO Error: disk full",
			"disk full",
		},
		"an unreadable file on another replica": {
			"Invalid Input Error: No magic bytes found at end of file '/data/b.parquet'  LINE 1: SELECT 'secret'  ^",
			"/data/b.parquet",
		},
		"joined errors": {
			errors.Join(errors.New("Out of Range Error: Overflow (secret)"), errors.New("secret")).Error(),
			"Out of Range Error",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			log := New(&out)
			log.Warn("query failed", "error", fmt.Errorf("wrapped: %w", errors.New(test.text)))
			log.With("error", errors.New(test.text)).Error("failed: "+test.text, "reason", test.text)
			assert.NotContains(t, out.String(), "secret")
			assert.Contains(t, out.String(), test.want)
		})
	}
}

func Test_LoggedErrors_OfTheSystem_StayWhole(t *testing.T) {
	for _, text := range []string{
		"IO Error: Cannot open file /obzly-data/x.parquet: No such file or directory",
		"Out of Memory Error: failed to allocate data of size 16.0 KiB (1.0 GiB/1.0 GiB used)",
		"context deadline exceeded",
		"No magic bytes found at end of file '/obzly-data/x.parquet'",
	} {
		var out bytes.Buffer
		New(&out).Error("failed", "error", errors.New(text), "count", 3)
		assert.Contains(t, out.String(), text)
		assert.Contains(t, out.String(), "count=3")
	}
	var out bytes.Buffer
	New(&out).Error("failed", "error",
		errors.New("Invalid Input Error: File '/obzly-data/x.parquet' too small to be a Parquet file"))
	assert.Contains(t, out.String(), "/obzly-data/x.parquet")
	out.Reset()
	var missing *nilError
	New(&out).Error("failed", "error", missing)
	assert.Contains(t, out.String(), "<nil>")
}

type nilError struct{ text string }

func (e *nilError) Error() string { return e.text }

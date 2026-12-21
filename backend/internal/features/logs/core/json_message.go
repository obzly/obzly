package logs_core

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// Re-indenting a JSON message grows with nesting depth squared (20 KB of
// nested brackets became 200 MB), so past these it is stored as sent.
const (
	MaxIndentedJSONDepth  = 32
	MaxIndentedJSONGrowth = 3
	IndentedJSONSlack     = 1024
)

// DecodeJSONMessage decodes a message that is one JSON object or array.
// Numbers stay json.Number, so a long numeric id is never rounded.
func DecodeJSONMessage(message string) (any, bool) {
	if message == "" || (message[0] != '{' && message[0] != '[') {
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(message))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return value, true
}

// IndentJSONMessage is message (decoded as value) indented two spaces with
// keys sorted, as ingest stores JSON messages by default, or message as sent
// when indenting would grow it too much.
func IndentJSONMessage(message string, value any) string {
	limit := len(message)*MaxIndentedJSONGrowth + IndentedJSONSlack
	if !indentedSizeWithin(message, MaxIndentedJSONDepth, limit) {
		return message
	}

	indented, err := json.MarshalIndent(value, "", "  ")
	// The estimate can't see numbers or escapes that re-encode longer.
	if err != nil || len(indented) > limit {
		return message
	}

	return string(indented)
}

// patternText is the text a message's pattern is taken from: a JSON object
// or array as ingest stores it by default (IndentJSONMessage), so one stored
// as sent (INGEST_COMPACT_JSON_MESSAGES) keeps the pattern hash it had when
// indented. An indented message comes back unchanged.
func patternText(message string) string {
	if !MayBeJSON(message) {
		return message
	}
	value, ok := DecodeJSONMessage(message)
	if !ok {
		return message
	}
	return IndentJSONMessage(message, value)
}

// MayBeJSON reports whether a trimmed message could be one JSON object or
// array, without decoding it.
func MayBeJSON(message string) bool {
	if len(message) < 2 {
		return false
	}
	first, last := message[0], message[len(message)-1]
	return (first == '{' && last == '}') || (first == '[' && last == ']')
}

// indentedSizeWithin estimates, without decoding, how long message would be
// once indented two spaces per level, and reports whether it nests no deeper
// than maxDepth and stays within limit bytes.
func indentedSizeWithin(message string, maxDepth, limit int) bool {
	size, depth := len(message), 0
	inString, escaped := false, false
	for i := 0; i < len(message); i++ {
		c := message[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				return false
			}
			size += 1 + 2*depth
		case '}', ']':
			depth = max(depth-1, 0)
			size += 1 + 2*depth
		case ',':
			size += 1 + 2*depth
		case ':':
			size++
		}
		if size > limit {
			return false
		}
	}
	return true
}

package mcp_server

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	logs_core "obzly/internal/features/logs/core"
)

// Agents write search forms of other products, which the search parser reads
// as something else without an error: level:(a OR b) looks for "a" or "b" in
// the message. The MCP tools refuse them and show the right form; the parser
// itself has to match the web page's.

// misreadForm is a form outside quotes that can't mean what it says. Its advice
// quotes nothing of the query, since it ends up in the log.
type misreadForm struct {
	pattern *regexp.Regexp
	advice  string
}

const (
	// searchField is a field name where a term can start.
	searchField  = `(?:^|[\s(])-?` + fieldName
	fieldName    = `[a-zA-Z_][a-zA-Z0-9_.]*`
	fieldOp      = `(?:!=|>=|<=|[:=<>])`
	spacesAdvice = "no spaces around an operator: write level=error or timestamp>=2026-12-29T10:00:00Z"
	inListAdvice = "IN lists are not supported: write (level=error OR level=fatal)"
	quoteAdvice  = " (put double quotes around text to search for it as it is)"
	starNote     = "* is matched as a character, except in field:* (has the field). field:value already finds the " +
		"value anywhere in the field, and an empty query matches every log."
	andOrNote   = "&& and || are matched as characters: write AND and OR."
	inNote      = "in is matched as a word: for a list write (host=web-1 OR host=web-2)."
	noValueNote = "A field= with a space after it is compared with an empty value: write field=value without spaces."
)

var (
	misreadForms = []misreadForm{
		// Alone, before a field term, or in an exact value; in other text, as in a
		// URL (url:/x?a=1&&b=2), they are characters.
		{regexp.MustCompile(`(?:^|[\s()"])(?:&&|\|\|)|(?:&&|\|\|)(?:[\s()"]|$)|` +
			searchField + fieldOp + `[^\s()?=&|]*(?:&&|\|\|)-?` + fieldName + fieldOp + `|` +
			searchField + `(?:!=|>=|<=|[=<>])[^\s()/?]*(?:&&|\|\|)|` +
			`(?:^|[\s(])[^\s()"/?:=<>]*(?:&&|\|\|)-?` + fieldName + fieldOp),
			"&& and || are not supported: write AND and OR"},
		{regexp.MustCompile(searchField + `\s*[=!]~`), "=~ and !~ (regex) are not supported: write field:value, " +
			"which finds the value anywhere in the field"},
		{regexp.MustCompile(searchField + `\s*` + fieldOp + `\s*\(`), "a field takes one value: write " +
			"(level=error OR level=fatal)"},
		// field = value and field =value, but not text like "listening :8080", "error <nil>" or "a => b".
		{regexp.MustCompile(searchField + `\s+(?:(?:!=|>=|<=|==?)(?:[^=<>~]|$)|:[\s"a-zA-Z_*]|[<>](?:\s|-?[0-9]))`),
			spacesAdvice},
	}
	inList     = regexp.MustCompile(`(?i)(?:^|[\s(])-?(` + fieldName + `)\s+(NOT\s+)?(IN)\s*\(([^()]*)`)
	numberList = regexp.MustCompile(`(?i)^\s*-?[0-9.]+(?:\s+(?:OR\s+)?-?[0-9.]+)*\s*$`)
	fieldTerm  = regexp.MustCompile(searchField + fieldOp)
	// valueApart is an operator with a space after it.
	valueApart = regexp.MustCompile(searchField + `(` + fieldOp + `)\s`)
	// nextTerm is a word that is a term of its own, not the value of a field=
	// before it, as -5, localhost:8080 or https://example.com can be.
	nextTerm = regexp.MustCompile(`^(?:-[a-zA-Z_"]|(` + fieldName + `)(!=|>=|<=|[=<>]|:[^0-9/]))`)
	hasField = regexp.MustCompile(`^-?` + fieldName + `:\*$`)
)

// parseSearch reads a tool's search query, refusing what would be misread.
func parseSearch(ctx context.Context, query string) (*logs_core.QueryNode, error) {
	unquoted := maskQuoted(query)
	if advice := misreadSearch(unquoted); advice != "" {
		return nil, errors.New("invalid query: " + advice + quoteAdvice)
	}
	parsed, err := logs_core.ParseSearchQuery(query)
	if err != nil {
		return nil, fmt.Errorf("invalid query: %w", err)
	}
	if call := callFrom(ctx); call != nil {
		call.queryNote = searchNote(unquoted)
	}
	return parsed, nil
}

// searchNote says how an accepted query was read where it may mean something else.
func searchNote(unquoted string) string {
	var notes []string
	if hasTrailingStar(unquoted) {
		notes = append(notes, starNote)
	}
	if strings.Contains(unquoted, "&&") || strings.Contains(unquoted, "||") {
		notes = append(notes, andOrNote)
	}
	for _, match := range inList.FindAllStringSubmatch(unquoted, -1) {
		if !fieldTerm.MatchString(match[4]) {
			notes = append(notes, inNote)
			break
		}
	}
	if _, noValue := valuesApart(unquoted); noValue {
		notes = append(notes, noValueNote)
	}
	return strings.Join(notes, " ")
}

func misreadSearch(unquoted string) string {
	for _, form := range misreadForms {
		if form.pattern.MatchString(unquoted) {
			return form.advice
		}
	}
	for _, match := range inList.FindAllStringSubmatch(unquoted, -1) {
		if isInList(match[1], match[2] != "", match[3], match[4]) {
			return inListAdvice
		}
	}
	if misread, _ := valuesApart(unquoted); misread {
		return spacesAdvice
	}
	return ""
}

// isInList tells field IN (a, b) from words before a group: logged in (admin OR root).
func isInList(field string, negated bool, in, group string) bool {
	if fieldTerm.MatchString(group) {
		return false
	}
	return negated || in == "IN" || strings.ContainsAny(group, `,"`) || numberList.MatchString(group) ||
		looksLikeField(field)
}

// looksLikeField tells a field name from a plain word.
func looksLikeField(word string) bool {
	return strings.ContainsAny(word, "_.") ||
		slices.ContainsFunc(logs_core.PredefinedQueryableFields, func(known logs_core.QueryableField) bool {
			return known.Name == strings.ToLower(word)
		})
}

// valuesApart finds field= value (misread). A field= or field!= before another
// term compares with nothing (the field is empty, or not), as any operator does
// before AND, OR, ")" or the end; noValue: that term could be meant as the value.
func valuesApart(unquoted string) (misread, noValue bool) {
	for rest := unquoted; ; {
		match := valueApart.FindStringSubmatchIndex(rest)
		if match == nil {
			return false, noValue
		}
		operator := rest[match[2]:match[3]]
		rest = rest[match[3]:]
		next := strings.TrimLeft(rest, " \t\r\n")
		if end := strings.IndexAny(next, " \t\r\n()"); end >= 0 {
			next = next[:end]
		}
		switch strings.ToUpper(next) {
		case "", "AND", "OR":
			continue
		}
		if operator != "=" && operator != "!=" {
			return true, false
		}
		if strings.EqualFold(next, "NOT") {
			continue
		}
		term := nextTerm.FindStringSubmatch(next)
		if term == nil || strings.HasPrefix(term[2], ":") && !looksLikeField(term[1]) {
			return true, false
		}
		noValue = noValue || term[1] != ""
	}
}

func hasTrailingStar(unquoted string) bool {
	for _, term := range strings.FieldsFunc(unquoted, func(r rune) bool { return strings.ContainsRune(" \t\n()", r) }) {
		if strings.HasSuffix(term, "*") && !hasField.MatchString(term) {
			return true
		}
	}
	return false
}

// maskQuoted replaces quoted text as the search parser finds it, so only what
// is outside quotes is checked. An unterminated quote is the parser's error.
func maskQuoted(query string) string {
	var out strings.Builder
	runes := []rune(query)
	for i := 0; i < len(runes); i++ {
		if runes[i] != '"' {
			out.WriteRune(runes[i])
			continue
		}
		for i++; i < len(runes) && runes[i] != '"'; i++ {
			if runes[i] == '\\' {
				i++
			}
		}
		out.WriteString(`""`)
	}
	return out.String()
}

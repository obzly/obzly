package aicontent

import (
	"regexp"
	"strings"
	"unicode"
)

// redaction is one pattern and what replaces a match.
type redaction struct {
	pattern *regexp.Regexp
	replace func(match string) string
}

// redactions run in order: secrets before cards, cards before phones, so a
// key's or card's digits aren't taken for a phone number.
var redactions = []redaction{
	fixed(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`, "[PRIVATE KEY]"),
	fixed(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`, "[TOKEN]"),
	fixed(`\b(?:sk|pk|rk)-(?:ant-|proj-|live-|test-)?[A-Za-z0-9_-]{16,}`, "[KEY]"),
	fixed(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`, "[KEY]"),
	fixed(`\bgh[pousr]_[A-Za-z0-9]{30,}`, "[KEY]"),
	fixed(`\bglpat-[A-Za-z0-9_-]{20,}`, "[KEY]"),
	fixed(`\bxox[abposr]-[A-Za-z0-9-]{10,}`, "[KEY]"),
	fixed(`\bAIza[0-9A-Za-z_-]{35}\b`, "[KEY]"),
	fixed(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]{16,}=*`, "Bearer [TOKEN]"),
	{
		pattern: regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|api[_-]?key|access[_-]?token|auth[_-]?token)` +
			`(\s*[:=]\s*)("?)[^\s"',;]{6,}`),
		replace: func(match string) string {
			sub := secretAssignment.FindStringSubmatch(match)
			return sub[1] + sub[2] + sub[3] + "[SECRET]"
		},
	},
	fixed(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`, "[EMAIL]"),
	{
		pattern: regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`),
		replace: func(match string) string {
			if luhnValid(match) {
				return "[CARD]"
			}
			return match
		},
	},
	fixed(`(?:\+\d{1,3}[ .-]?)?\(?\d{2,4}\)?[ .-]\d{3,4}[ .-]\d{3,4}\b`, "[PHONE]"),
}

var secretAssignment = regexp.MustCompile(`(?i)^(\w+)(\s*[:=]\s*)("?)`)

// Redact replaces emails, keys and tokens, card numbers and phone numbers
// in text. It's a best effort: it can't know every secret's format.
func Redact(text string) string {
	for _, r := range redactions {
		text = r.pattern.ReplaceAllStringFunc(text, r.replace)
	}
	return text
}

func fixed(pattern, replacement string) redaction {
	return redaction{pattern: regexp.MustCompile(pattern), replace: func(string) string { return replacement }}
}

// luhnValid: the card number check digit, over the digits of number.
func luhnValid(number string) bool {
	digits := strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, number)
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

package rum_receiving

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"unicode"

	rum_core "obzly/internal/features/rum/core"
)

const secretNames = `(?:token|secret|password|passwd|pwd|api[_-]?key|session[_-]?id)`

var (
	// The browser script has the same patterns (frontend/rum/src/mask.ts), and
	// both sides run the cases in rum/core/testdata/mask_texts.json.
	webAddress    = regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>()]+`)
	relativeQuery = regexp.MustCompile(`/[^\s"'<>()?#/]*[?#][^\s"'<>()]*`)
	position      = regexp.MustCompile(`(?::\d+){1,2}$`)
	framePosition = regexp.MustCompile(`(?::\d+){2}$`)
	scriptFile    = regexp.MustCompile(`(?i)\.[cm]?[jt]sx?$`)
	// What is left of an address without a slash, or cut in two by a parenthesis.
	parameter     = regexp.MustCompile(`(?:[?&][\w.\-%\[\]]+|#[\w.\-%]+)=[^\s"]*`)
	webToken      = regexp.MustCompile(`(^|[^\w\-])eyJ[\w\-]{5,}(?:\.[\w\-]*)+`)
	authorization = regexp.MustCompile(
		`(?i)\b(authorization\\*["']?\s*[:=]\s*\\*["']?(?:bearer|basic)[ \t]+)[^\s"'\\]+`)
	// "Basic authentication failed" is no credential, nor is any other word.
	credential      = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[\w.~+/=\-]{16,}`)
	credentialStart = regexp.MustCompile(`^\w+\s+`)
	// An "=" or a quoted name with a quoted value: "Invalid token: expired" stays.
	secret = regexp.MustCompile(`(?i)(` + secretNames + `(?:=|\\*["']\s*:\s*)\\*)` +
		`(?:(")(?:[^"\\\n]|\\.)+|(')(?:[^'\\\n]|\\.)+)` +
		`|(` + secretNames + `=)[^\s"'&,;(){}\[\]]+`)
	email = regexp.MustCompile(`(?i)[\w.%+\-]+(?:@|%40)[a-z\d\-]+(?:\.[a-z\d\-]+)+`)
	// Phone, order and card numbers, a card's with spaces or dashes too.
	longDigits = regexp.MustCompile(`:?\d(?:[ -]?\d){11,}|:?\d{6,}`)
	frameLine  = regexp.MustCompile(`^\s*at\s|:\d+:\d+\)?\s*$`)

	// frame is one line of a V8 ("at fn (file:1:2)") or a Firefox and Safari
	// ("fn@file:1:2") stack.
	frame = regexp.MustCompile(`^(?:at (?:async )?(?:(.+?) \()?|([^@]*)@)(\S+?)(?::\d+){1,2}\)?$`)
	host  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*://[^/]*`)

	quoted  = regexp.MustCompile("\"[^\"]*\"|'[^']*'|`[^`]*`")
	hexID   = regexp.MustCompile(`(?i)\b(?:0x[0-9a-f]+|[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{8,})\b`)
	numbers = regexp.MustCompile(`\d+`)
)

// safeText is a page's text as it is stored. The script sends no more than
// limit; from anyone else, the rest isn't worth the time masking takes. Cutting
// twice leaves no half of an email at the end.
func safeText(text string, limit int, keepLines bool) string {
	text = rum_core.Truncate(clean(text, keepLines), 2*limit)
	return rum_core.Truncate(maskText(text), limit)
}

// clean strips control characters, and the ones that reorder text on screen.
// Line breaks and tabs stay in a stack and become spaces elsewhere.
func clean(s string, keepLines bool) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			if keepLines {
				return r
			}
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r):
			return -1
		}
		return r
	}, s)
}

// maskText removes what a page may have put into an error's text: addresses'
// queries and ids, tokens and passwords, emails and long numbers.
func maskText(text string) string {
	if strings.Contains(text, "://") {
		text = webAddress.ReplaceAllStringFunc(text, maskAddress)
	}
	if strings.ContainsAny(text, "?#") {
		text = relativeQuery.ReplaceAllStringFunc(text, func(address string) string {
			return address[:strings.IndexAny(address, "?#")] + framePosition.FindString(address)
		})
	}
	if strings.IndexByte(text, '=') >= 0 && strings.ContainsAny(text, "?&#") {
		text = parameter.ReplaceAllString(text, "")
	}
	text = maskSecrets(text)
	if strings.IndexByte(text, '@') >= 0 || strings.Contains(text, "%40") {
		text = email.ReplaceAllStringFunc(text, func(address string) string {
			_, domain, found := cutLast(address, "@")
			if !found {
				_, domain, _ = cutLast(address, "%40")
			}
			if rum_core.IsVersion(domain) {
				return address
			}
			return "{email}"
		})
	}
	if !longDigits.MatchString(text) {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		inFrame := frameLine.MatchString(line)
		lines[i] = longDigits.ReplaceAllStringFunc(line, func(digits string) string {
			if digits[0] != ':' {
				return "{number}"
			}
			// A minified bundle is one line, with columns in the millions.
			if inFrame && len(digits) <= len(":12345678") {
				return digits
			}
			return ":{number}"
		})
	}
	return strings.Join(lines, "\n")
}

func maskSecrets(text string) string {
	if strings.Contains(text, "eyJ") {
		text = webToken.ReplaceAllString(text, "$1{token}")
	}
	lower := strings.ToLower(text)
	if containsAny(lower, "bearer", "basic") {
		text = authorization.ReplaceAllString(text, "$1{token}")
		text = credential.ReplaceAllStringFunc(text, func(found string) string {
			scheme := credentialStart.FindString(found)
			if !strings.ContainsFunc(found[len(scheme):], isTokenRune) {
				return found
			}
			return scheme + "{token}"
		})
	}
	if strings.ContainsAny(text, `="'`) && containsAny(lower, "token", "secret", "passw", "pwd", "api", "session") {
		text = secret.ReplaceAllString(text, "$1$2$3$4{secret}")
	}
	return text
}

// isTokenRune: ordinary words have none of these.
func isTokenRune(r rune) bool {
	return r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || strings.ContainsRune("._~+/=", r)
}

func cutLast(s, separator string) (before, after string, found bool) {
	if i := strings.LastIndex(s, separator); i >= 0 {
		return s[:i], s[i+len(separator):], true
	}
	return s, "", false
}

func containsAny(text string, words ...string) bool {
	return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(text, word) })
}

// maskAddress is an address inside a text: masked like a request's, keeping a
// stack frame's position and its script's name, which a stack is useless without.
func maskAddress(address string) string {
	where := ""
	if _, afterScheme, _ := strings.Cut(address, "://"); strings.Contains(afterScheme, "/") {
		where = position.FindString(address)
		address = strings.TrimSuffix(address, where)
	}
	masked, ok := rum_core.MaskURL(address)
	if !ok {
		return "{url}"
	}
	if end := strings.IndexAny(address, "?#"); end >= 0 {
		address = address[:end]
	}
	file := address[strings.LastIndexByte(address, '/')+1:]
	if scriptFile.MatchString(file) && !strings.Contains(file, "@") && !strings.HasSuffix(masked, file) {
		masked = masked[:strings.LastIndexByte(masked, '/')+1] + file
	}
	return masked + where
}

// errorGroup is the same for the same error: its name, its message without
// the parts that vary, and where it was thrown. The line isn't part of it, so
// a new release doesn't make every known error look new.
func errorGroup(name, message, stack string) string {
	function, file := firstFrame(stack)
	function = comparableName(function)
	sum := sha256.Sum256([]byte(name + "\n" + withoutValues(message) + "\n" + function + "\n" + file))
	return hex.EncodeToString(sum[:8])
}

// comparableName is a function's name as every browser family gives it: Chrome
// says "HTMLButtonElement.<anonymous>", "Cart.pay", "new Cart" and
// "Object.pay [as onclick]", Firefox "", "pay", "Cart" and "pay". Safari's
// "global code" and Firefox's "pay/<" are code without a name too.
func comparableName(function string) string {
	function, _, _ = strings.Cut(function, " [as ")
	function = strings.TrimPrefix(function, "new ")
	function = function[strings.LastIndexByte(function, '.')+1:]
	switch {
	case function == "<anonymous>", function == "anonymous", strings.HasSuffix(function, "<"),
		function == "global code", function == "module code":
		return ""
	}
	return function
}

func withoutValues(s string) string {
	s = quoted.ReplaceAllString(s, "?")
	s = hexID.ReplaceAllString(s, "?")
	return numbers.ReplaceAllString(s, "?")
}

// firstFrame is a stack's first function and script, without host, query,
// position and build hash.
func firstFrame(stack string) (function, file string) {
	for line := range strings.Lines(stack) {
		found := frame.FindStringSubmatch(strings.TrimSpace(line))
		if found == nil {
			continue
		}
		file, _, _ = strings.Cut(host.ReplaceAllString(found[3], ""), "?")
		folder, name := file[:strings.LastIndexByte(file, '/')+1], file[strings.LastIndexByte(file, '/')+1:]
		parts := strings.FieldsFunc(name, func(r rune) bool { return r == '.' || r == '-' })
		for i, part := range parts {
			if isBuildHash(part) {
				parts[i] = "?"
			}
		}
		return found[1] + found[2], folder + strings.Join(parts, ".")
	}
	return "", ""
}

// isBuildHash: main.3f2a9c1d.js, index-BxK9s2Qd.js.
func isBuildHash(part string) bool {
	if len(part) < 8 {
		return false
	}
	return strings.ContainsAny(part, "0123456789") ||
		len(part) == 8 && strings.ToLower(part) != part && strings.ToUpper(part) != part
}

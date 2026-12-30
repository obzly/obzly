package logs_core

import (
	"crypto/md5" //nolint:gosec // a stable, short content fingerprint - not used for security
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// PatternHashField is the field a log's message pattern is filtered and
// grouped by ("pattern.hash:3f9c0a1b2c4d"). Stored at ingest; older rows
// compute it from the message, in SQL and in Live Tail alike.
const PatternHashField = "pattern_hash"

// PatternMaxChars: a template keeps its first this many code points (as
// DuckDB's left() counts): the start tells a message's kind apart.
const PatternMaxChars = 1024

// patternInputChars: the message's first this many code points are masked,
// then the template is cut to PatternMaxChars. Version 1 cut the message
// first, so where the cut fell moved with the values before it; rule cost
// grows with length on every ingested log.
const patternInputChars = 4096

// PatternHashLength is the hex characters of a pattern's MD5 kept as its hash
// (48 bits: enough per project, short enough for a search bar).
const PatternHashLength = 12

// PatternRule is one normalization step, applied in PatternRules order. The
// regexes are RE2, which Go and DuckDB's regexp_replace both implement, so
// stored search and Live Tail agree (Test_PatternTemplate_AgreesWithDuckDB).
type PatternRule struct {
	Regex       string
	Replacement string
}

// PatternRules masks the parts of a message that vary between otherwise
// identical lines. Order matters: wider shapes (UUIDs, timestamps, IPs, hex
// ids) go before the catch-all number rule. Replacements insert literally,
// but for ${n} group references (PatternTemplateSQL writes DuckDB's \n).
var PatternRules = []PatternRule{
	{`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`, "<uuid>"},
	{`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?`, "<ts>"},
	{`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}(?::\d+)?\b`, "<ip>"},
	{`\b0[xX][0-9a-fA-F]+\b`, "<hex>"},
	{`\b[0-9a-fA-F]{16,}\b`, "<hex>"},
	// A number with an optional short unit ("12.5ms", "3s"); without the unit
	// every distinct duration made its own pattern.
	{`\b\d+(?:\.\d+)?(?:[a-zA-Z]{1,3})?\b`, "<num>"},
	// Version 2 (PatternVersion) runs on version 1's templates. A template
	// none of these change keeps its hash, so busy patterns keep their
	// history; long messages with JSON payloads, names and generated IDs
	// stop making a pattern per line (1.4 M patterns in 3.6 h of 27 M lines).
	{`[A-Za-z0-9._%+*<>-]+@[A-Za-z0-9*<>-]+(?:\.[A-Za-z0-9*<>-]+)*\.[A-Za-z]{2,}`, "<email>"},
	// A word of 6 or more characters with a digit left after the number
	// rule: generated IDs ("CTSOMRC042", "Plan_2D_Gold"), not "utf8" or "k8s".
	{`\b(?:\w{5,}\d\w*|\w\d\w{4,}|\w{2}\d\w{3,}|\w{3}\d\w{2,}|\w{4}\d\w+|\d\w{5,})\b`, "<id>"},
	// A Kubernetes pod or ReplicaSet suffix: its generator's alphabet has
	// no vowels and no 0, 1 or 3.
	{`-[bcdfghjklmnpqrstvwxz2456789]{5}\b`, "-<pod>"},
	// A quoted value after a colon (JSON, "key": "value") unless it is an
	// upper-case constant with an underscore ("action": "QUERY_STARTED");
	// short codes ("EUR", "US") vary per line. Then a value cut off at the
	// end of the input.
	{`:\s*"(?:[^"\\]|\\.)*[^A-Z_"\\](?:[^"\\]|\\.)*"`, ":<str>"},
	{`:\s*"[A-Z]*"`, ":<str>"},
	{`:\s*"[^"]*$`, ":<str>"},
	// An unquoted key=value value, unless an upper-case constant with an
	// underscore; quoted ones (logfmt's msg="...") stay.
	{`=[^\s,;|&"'()\[\]{}<>]*[^A-Z_\s,;|&"'()\[\]{}<>][^\s,;|&"'()\[\]{}<>]*`, "=<v>"},
	{`=[A-Z]+\b`, "=<v>"},
	// Version 3: a quoted HTTP request line keeps its method only, then a
	// quoted value after a space: names and messages quoted in prose ("Cache
	// miss for product "Alpine Denim Scarf""). Not a JSON key (a colon
	// follows), a value after a colon or "=" (the rules above decided those),
	// or one already holding a placeholder ("GET <path>", "took <num>").
	{`"([A-Z]{3,7}) [^"\s]* HTTP/<num>"`, `"${1} <path>"`},
	{`([^:=\s])\s"(?:[^"\\<]|\\.)*"([^:]|$)`, `${1} "<str>"${2}`},
	// Version 4's rules, in patternVersions' order (pattern_v4.go).
	ruleColours:         {`(?:\x1b|\\u001b)\[[0-9;?]*[A-Za-z]`, ""},
	ruleKlogHeader:      {`^([IWEF])\d{4} \d{2}:\d{2}:\d{2}\.\d+ +\d+ `, "${1}<ts> "},
	ruleJSONLevelName:   {`(\n  "` + jsonLevelKey + `"): "([A-Za-z]{1,13})"`, "${1}" + keptColon + `"${2}"`},
	ruleJSONLevelNumber: {`(\n  "` + jsonLevelKey + `"): ([1-6]0)\b`, "${1}" + keptColon + "_${2}"},
	ruleJSONLevelled:    {`(?s)^\{(.*` + keptColon + `)`, "{" + jsonOther + "${1}"},
	ruleJSONError: {
		`(?s)^\{` + jsonOther + `(.*` + keptColon + `(?:"(?i:` + errorLevels + `)"|_[56]0\b))`,
		"{" + jsonError + "${1}",
	},
	ruleJSONText: {
		`(?s)^(\{[` + jsonOther + jsonError + `].*\n  "` + jsonTextKey + `"): "`, "${1}" + keptColon + `"`,
	},
	ruleJSONTextPayload: {
		`(?s)(\n  "` + jsonTextKey + `"` + keptColon + `"[^"\\{]*?)(?:\\.|\\$|\{|\[[\w .:/-]*[^\w .:/\-\]"\\])(?:[^"\\]|\\.)*\\?(?:"|$)`,
		`${1}<str>"`,
	},
	ruleJSONTextDetail: {
		`(?s)^(\{` + jsonOther + `.*\n  "` + jsonTextKey + `"` + keptColon + `"[^"]*?: )[^"]*"`, `${1}<str>"`,
	},
	ruleJSONTextLong: {`(\n  "` + jsonTextKey + `")` + keptColon + `"[^"]{121}[^"]*(?:"|$)`, "${1}:<str>"},
	ruleJSONUnmark:   {`^\{[` + jsonOther + jsonError + `]`, "{"},
	ruleErrorName:    {`"\s*:\s*"([\w.$]*(?:Error|Exception))"`, `"` + keptColon + `"${1}"`},
	ruleJSONStatus: {
		`"([\w.]*(?:status|Status|status_code|statusCode|StatusCode|response_code|responseCode))"\s*:\s*"?([1-5])\d\d"?([,\s}]|$)`,
		`"${1}"` + keptColon + "_${2}xx${3}",
	},
	ruleLogfmtLevel: {`\b(level|lvl|severity)=([A-Za-z]{1,13})\b`, "${1}" + keptEquals + "${2}"},
	ruleLogfmtStatus: {
		`\b([\w.]*(?:status|status_code|statusCode|response_code))="?([1-5])\d\d\b"?`,
		"${1}" + keptEquals + "_${2}xx",
	},
	ruleHealthRequestStatus: {
		`"([A-Z]{3,7}) ` + healthPath + ` HTTP/\d(?:\.\d)?" ([1-5])\d\d\b`, `"${1} <health>"` + keptSpace + "_${2}xx",
	},
	ruleRequestStatus: {
		`"([A-Z]{3,7}) [^"\s]* HTTP/\d(?:\.\d)?" ([1-5])\d\d\b`, `"${1} <path>"` + keptSpace + "_${2}xx",
	},
	ruleURL: {
		`(^|[^=\w])((?:https?|wss?|s3|gs)://[^/?\s"'<>()]+)[/?][^\s"'<>()]*`, "${1}${2}/<path>",
	},
	ruleHealthPathStatus: {
		`\b(` + httpMethod + `) ` + healthPath + ` ([1-5])\d\d\b`,
		"${1} <health>" + keptSpace + "_${2}xx",
	},
	rulePathStatus: {`\b(` + httpMethod + `) /[^\s"]* ([1-5])\d\d\b`, "${1} <path>" + keptSpace + "_${2}xx"},
	ruleHealthPath: {
		`\b(` + httpMethod + `)(\s+"?)` + healthPath + `(?: HTTP/[\d.]+)?([\s"]|$)`,
		"${1}${2}<health>${3}",
	},
	rulePath: {`\b(` + httpMethod + `)(\s+"?)/[^\s"]*(?: HTTP/[\d.]+)?`, "${1}${2}<path>"},
	ruleMonthDate: {
		`\b(?:(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun),? +)?(?:\d{1,2}[ /-]` + monthName + `[ /-]\d{4}|` + monthName +
			` +\d{1,2}(?:,? \d{4})?)[ :]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?: (?:[A-Z]{3,4} )?\d{4}\b| (?:GMT|UTC)\b| [+-]\d{4}\b)?`,
		"<ts>",
	},
	ruleIPv6: {
		`\b(?:(?:[23][0-9a-fA-F]{3}|[fF][cdeCDE][0-9a-fA-F]{2})(?::[0-9a-fA-F]{1,4}){0,6}::(?:[0-9a-fA-F]{1,4}(?::[0-9a-fA-F]{1,4})*)?|(?:[0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}\b)`,
		"<ip>",
	},
	ruleMAC:      {`\b(?:[0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}\b`, "<mac>"},
	ruleDuration: {`\b(?:(?:\d+[dhm])+\d+(?:\.\d+)?(?:[hms]|ms|[µμ]s)|\d+(?:\.\d+)?[µμ]s)\b`, "<num>"},
	ruleOutcome: {
		`("(?:[\w.]*[._])?(?:ok|success|succeeded|successful|failed|failure|error|errors|err|is_error|isError|healthy|valid|allowed|timeout|timed_out)")\s*:\s*(true|false|null)\b`,
		"${1}" + keptColon + "${2}",
	},
	ruleBool:          {`(["']\s*):\s*(?:true|false|null|True|False|None)\b`, "${1}: <bool>"},
	ruleRestoreEquals: {keptEquals + `_?`, "="},
	ruleRestoreColon:  {keptColon + `_?`, ": "},
	ruleRestoreSpace:  {keptSpace + `_?`, " "},
	ruleSingleKey:     {`([{,]\s*)'([\w .-]+)'(\s*:)`, "${1}" + keptQuote + "${2}" + keptQuote + "${3}"},
	ruleSingleQuoted:  {`(^|[\s=(,:\[{@])'[^'\n]*'`, "${1}'<str>'"},
	ruleRestoreSingle: {keptQuote, "'"},
	ruleJSONList:      {`(["']\s*:\s*)\[\s*` + listItem + `(?:,\s*` + listItem + `)*\s*\]`, "${1}[<list>]"},
	ruleList:          {`\[\s*` + listItem + `(?:,\s*` + listItem + `)+\s*\]`, "[<list>]"},
	ruleNumberList:    {`<num>(?:,\s*-?<num>)+`, "<num>"},
	ruleQuotedList:    {`'<str>'(?:,\s*'<str>')+`, "'<str>'"},
}

// PatternLineTemplates (version 3) give a whole message one template when
// it matches, before PatternRules: an access log's path, sizes, referrer
// and user agent made a pattern per line (two thirds of a lab Site's
// patterns were seen once), and the number rule would mask the status.
// The method and status class (2xx, 5xx) stay. ${n} refers to a group (Go);
// PatternTemplateSQL writes it as DuckDB's \n.
var PatternLineTemplates = []PatternRule{
	// Common and combined log format: nginx, ingress-nginx, Apache, Python.
	{`(?s)^\S+ \S+ \S+ \[[^\]]*\] "([A-Z]+) [^"]*" ([1-5])\d\d\b.*`, `<ip> - - [<ts>] "${1} <path>" ${2}xx`},
	// Envoy's default access log.
	{`(?s)^\[[^\]]*\] "([A-Z]+) [^"]*" ([1-5])\d\d\b.*`, `[<ts>] "${1} <path>" ${2}xx`},
	// Version 4's (pattern_v4.go).
	lineHealth: {
		`(?s)^` + accessLogStart + healthRequest, `<ip> - - [<ts>] "${1} <health>" ${2}${3}xx`,
	},
	lineAccessLogPrefixed: {
		`(?s)^` + accessLogDated + ` "([A-Z]+) [^"]*" ([1-5])\d\d\b.*`, `<ip> - - [<ts>] "${1} <path>" ${2}xx`,
	},
	lineEnvoyHealth: {`(?s)^\[[^\]]*\]` + healthRequest, `[<ts>] "${1} <health>" ${2}${3}xx`},
	lineGinHealth: {
		`(?s)^\[GIN\] [^|]*\| *([1-5])\d\d *\|[^|]*\|[^|]*\| *([A-Z]+) +"` + healthPath + `".*`,
		`[GIN] <ts> | ${1}xx | ${2} <health>`,
	},
	lineGin: {
		`(?s)^\[GIN\] [^|]*\| *([1-5])\d\d *\|[^|]*\|[^|]*\| *([A-Z]+) .*`, `[GIN] <ts> | ${1}xx | ${2} <path>`,
	},
}

// PatternVersion is the current version of the rules (patternVersions).
// Logs keep the hash they were stored with, so comparisons that reach back
// before a version started skip the patterns it regrouped
// (PatternRegrouped).
const PatternVersion = 4

// patternVersion is one version of the rules: how much of a message it
// masks, the PatternRules (indices) to run first, the PatternLineTemplates
// to try then, and the rules for a line none of those match, in order.
type patternVersion struct {
	inputChars    int
	first         []int
	lineTemplates []int
	rules         []int
}

var patternVersions = map[int]patternVersion{
	1: {inputChars: PatternMaxChars, rules: ruleRange(0, 6)},
	2: {inputChars: patternInputChars, rules: ruleRange(0, 14)},
	3: {inputChars: patternInputChars, lineTemplates: ruleRange(0, 2), rules: ruleRange(0, 16)},
	4: patternVersion4,
}

// PatternRules' indices of the rules applied without their regex.
const (
	patternRuleLongHex = 4
	patternRuleNumber  = 5
	patternRuleID      = 7
)

var compiledPatternRules = compileRules(PatternRules)

var compiledLineTemplates = compileRules(PatternLineTemplates)

// MessagePattern returns a stored message's template under PatternVersion,
// at most PatternMaxChars code points. A JSON message is templated as ingest
// indents it by default (patternText), however it was stored.
func MessagePattern(message string) string {
	return MessagePatternOf(patternText(message), PatternVersion)
}

// MessagePatternOf is the template of message's text, as given, under the
// given version.
func MessagePatternOf(message string, version int) string {
	spec := patternVersions[version]
	input := applyPatternRules(cutCodePoints(message, spec.inputChars), spec.first)
	for _, i := range spec.lineTemplates {
		if lineTemplateNeeds[i](input) && compiledLineTemplates[i].MatchString(input) {
			template := compiledLineTemplates[i].ReplaceAllString(input, PatternLineTemplates[i].Replacement)
			return cutCodePoints(template, PatternMaxChars)
		}
	}
	return cutCodePoints(applyPatternRules(input, spec.rules), PatternMaxChars)
}

// PatternRegrouped reports whether an earlier version that a baseline
// starting at from reaches gave message another pattern: its hash then
// stopped where the current one started, so against that baseline it
// looks new (or, under the old hash, dropped).
func PatternRegrouped(message string, from time.Time) bool {
	message = patternText(message)
	current := MessagePatternOf(message, PatternVersion)
	for _, version := range PatternVersionsReached(from) {
		if MessagePatternOf(message, version) != current {
			return true
		}
	}
	return false
}

func compileRules(rules []PatternRule) []*regexp.Regexp {
	compiled := make([]*regexp.Regexp, len(rules))
	for i, rule := range rules {
		compiled[i] = regexp.MustCompile(rule.Regex)
	}
	return compiled
}

func ruleRange(from, to int) []int {
	indices := make([]int, 0, to-from)
	for i := from; i < to; i++ {
		indices = append(indices, i)
	}
	return indices
}

// cutCodePoints is text's first limit code points.
func cutCodePoints(text string, limit int) string {
	if len(text) <= limit {
		return text // at most limit bytes, so at most that many code points
	}
	count := 0
	for i := range text {
		if count == limit {
			return text[:i]
		}
		count++
	}
	return text
}

// PatternHashes is message's hash under PatternVersion, then under each
// earlier version where it differs, newest first: what a rule saved before
// a version change matches.
func PatternHashes(message string) []string {
	return patternHashesOfText(patternText(message))
}

func patternHashesOfText(text string) []string {
	hashes := []string{PatternHashOf(MessagePatternOf(text, PatternVersion))}
	for version := PatternVersion - 1; version >= 1; version-- {
		if hash := PatternHashOf(MessagePatternOf(text, version)); !slices.Contains(hashes, hash) {
			hashes = append(hashes, hash)
		}
	}
	return hashes
}

// PatternOfHash is the template a stored hash stands for, told from one of its
// logs: a log keeps the hash of the version it was stored under, whose
// template is not today's.
func PatternOfHash(message, hash string) string {
	message = patternText(message)
	current := MessagePatternOf(message, PatternVersion)
	if PatternHashOf(current) == hash {
		return current
	}
	for version := PatternVersion - 1; version >= 1; version-- {
		if pattern := MessagePatternOf(message, version); PatternHashOf(pattern) == hash {
			return pattern
		}
	}
	return current
}

// PatternHashOf returns the PatternHashField value for an already-computed
// template (MessagePattern's output).
func PatternHashOf(pattern string) string {
	sum := md5.Sum([]byte(pattern)) //nolint:gosec // fingerprint, not security
	return hex.EncodeToString(sum[:])[:PatternHashLength]
}

// PatternHash returns the PatternHashField value for a stored message.
func PatternHash(message string) string {
	return PatternHashOf(MessagePattern(message))
}

// ingestPatternVersion is PatternVersion, but in tests that need logs stored
// before it (StoreUnderPatternVersionForTest).
var ingestPatternVersion = PatternVersion

// PatternHash is the log's PatternHashField value. Only a message that may be
// JSON kept as sent needs patternText's decoding: any other is stored as
// default ingest leaves it.
func (l *LogItem) PatternHash() string {
	return PatternHashOf(MessagePatternOf(l.patternText(), ingestPatternVersion))
}

// PatternHashes is PatternHashes for the log (LogItem.PatternHash's shortcut).
func (l *LogItem) PatternHashes() []string {
	return patternHashesOfText(l.patternText())
}

// HasServerErrorStatus: the message is a request's line with a 5xx status, as
// the pattern rules read one from access logs, JSON and key=value text.
func (l *LogItem) HasServerErrorStatus() bool {
	return strings.Contains(MessagePatternOf(l.patternText(), PatternVersion), "5xx")
}

func (l *LogItem) patternText() string {
	if l.JSONAsSent {
		return patternText(l.Message)
	}
	return l.Message
}

// PatternTemplateSQL compiles PatternRules into nested DuckDB
// regexp_replace() calls over column, the SQL twin of MessagePatternOf at
// PatternVersion (it can't re-indent JSON: it only runs for rows stored
// before pattern_hash, whose JSON messages were all indented). Rules are
// constants; single quotes are still doubled to keep the literal closed.
func PatternTemplateSQL(column string) string {
	spec := patternVersions[PatternVersion]
	input := patternRulesSQL(fmt.Sprintf("left(COALESCE(%s, ''), %d)", column, spec.inputChars), spec.first)
	expr := patternRulesSQL(input, spec.rules)
	if len(spec.lineTemplates) > 0 {
		var cases strings.Builder
		for _, i := range spec.lineTemplates {
			line := PatternLineTemplates[i]
			fmt.Fprintf(&cases, "WHEN regexp_matches(%s, '%s') THEN regexp_replace(%s, '%s', '%s') ",
				input, sqlLiteral(line.Regex), input, sqlLiteral(line.Regex),
				sqlLiteral(sqlReplacement(line.Replacement)))
		}
		expr = "CASE " + cases.String() + "ELSE " + expr + " END"
	}
	return fmt.Sprintf("left(%s, %d)", expr, PatternMaxChars)
}

// patternRulesSQL is applyPatternRules over expr in SQL.
func patternRulesSQL(expr string, indices []int) string {
	for _, i := range indices {
		expr = fmt.Sprintf(
			"regexp_replace(%s, '%s', '%s', 'g')",
			expr, sqlLiteral(PatternRules[i].Regex), sqlLiteral(sqlReplacement(PatternRules[i].Replacement)),
		)
	}
	return expr
}

// sqlReplacement writes a Go replacement's ${n} group references as
// DuckDB's \n.
func sqlReplacement(replacement string) string {
	return groupReference.ReplaceAllString(replacement, `\$1`)
}

var groupReference = regexp.MustCompile(`\$\{(\d)\}`)

// PatternHashSQL is the SQL twin of PatternHash.
func PatternHashSQL(column string) string {
	return fmt.Sprintf("left(md5(%s), %d)", PatternTemplateSQL(column), PatternHashLength)
}

// StoredPatternHashSQL is a row's pattern_hash column, else computed from
// message (COALESCE evaluates the fallback only for NULL rows).
var StoredPatternHashSQL = "COALESCE(pattern_hash, " + PatternHashSQL("message") + ")"

func sqlLiteral(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}

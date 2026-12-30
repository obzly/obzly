package logs_core

import (
	"strings"
	"unicode/utf8"
)

// Version 4 of the pattern rules (PatternRules, PatternLineTemplates): what
// they are made of, their order, and the shortcuts that keep them cheap.

// Marks that hide a part to keep from the rules after it: they stand for the
// "=", ": ", " " or "'" next to it until a last rule puts that back. In front
// of a kept number goes a "_", so that the number rules don't see a word start.
const (
	keptEquals = "\x1c"
	keptColon  = "\x1d"
	keptSpace  = "\x1e"
	keptQuote  = "\x1f"
	// After a JSON message's first brace while its text is cut: it has a level,
	// jsonError an error one.
	jsonOther = "\x1f"
	jsonError = "\x1e"
)

// maxKeptJSONText: a longer JSON message text is a payload or something a
// person wrote, and would be a pattern of its own.
const maxKeptJSONText = 120

const (
	// Keys at the top of an indented JSON message.
	jsonLevelKey = `(?:@l|@level|Level|LogLevel|level|levelname|log\.level|log_level|loglevel|lvl|severity|severityText|severity_text)`
	jsonTextKey  = `(?:@m|@message|@mt|Message|MessageTemplate|event|message|msg)`
	errorLevels  = `alert|crit|critical|emerg|emergency|err|error|fatal|panic|severe`

	httpMethod = `GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS`
	monthName  = `(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]*`

	// Well-known health check paths. "health" and "ping" can be a page too, so
	// only at the root or under a path that isn't one.
	healthPath = `(?:(?:/[^\s"?/]+)*/(?:healthz|livez|readyz|healthcheck|health[-_]check|liveness|readiness)` +
		`|(?:/(?:api|actuator|management|internal|v\d+))*/(?:health|ping)|/-/(?:healthy|ready))` +
		`(?:/(?:live|ready|liveness|readiness|startup))?/?(?:\?[^\s"]*)?`
	healthChecker = `(?:kube-probe/|ELB-HealthChecker/|GoogleHC/|Amazon-Route53-Health-Check-Service|Consul Health Check|` +
		`Edge Health Probe|Load Balancer Agent|obzly-probe)`
	healthRequest = ` "([A-Z]+) (?:` + healthPath + ` HTTP/[^"]*" ([1-5])\d\d\b` +
		`|[^"]*" ([1-5])\d\d\b[^\n]*"` + healthChecker + `).*`

	// An access log line up to the request: as the first line template has it, or
	// with more before the date (addresses, a virtual host, a name with spaces).
	accessLogDated = `[^"\[]+ \[\d{1,2}/[A-Z][a-z]{2}/\d{4}[^\]]*\]`
	accessLogStart = `(?:\S+ \S+ \S+ \[[^\]]*\]|` + accessLogDated + `)`

	listItem = `(?:"(?:[^"\\]|\\.)*"|<\w+>|-<num>|true|false|null|'<str>')`
)

// PatternRules' indices of version 4's rules.
const (
	// Colours split words ("[32mINFO") and hid the level.
	ruleColours = 16 + iota
	// Kubernetes component lines start with the date ("I1229 23:59:59.1 1 ").
	ruleKlogHeader
	// An indented JSON message with a level keeps it and its text ("msg"), up to
	// data in it: a brace, a list, a quote or, unless it is an error, what
	// follows ": ". Go does these at once (keepJSONText).
	ruleJSONLevelName
	ruleJSONLevelNumber
	ruleJSONLevelled
	ruleJSONError
	ruleJSONText
	ruleJSONTextPayload
	ruleJSONTextDetail
	ruleJSONTextLong
	ruleJSONUnmark
	ruleErrorName
	// An HTTP status keeps its class, as in access logs.
	ruleJSONStatus
	ruleLogfmtLevel
	ruleLogfmtStatus
	ruleHealthRequestStatus
	ruleRequestStatus
	ruleURL
	ruleHealthPathStatus
	rulePathStatus
	ruleHealthPath
	rulePath
	ruleMonthDate
	ruleIPv6
	ruleMAC
	ruleDuration
	// JSON true, false and null, but not where they tell how it went ("ok": false).
	ruleOutcome
	ruleBool
	ruleRestoreEquals
	ruleRestoreColon
	ruleRestoreSpace
	// A quoted value, not a key of a printed Python dict.
	ruleSingleKey
	ruleSingleQuoted
	ruleRestoreSingle
	ruleJSONList
	ruleList
	ruleNumberList
	ruleQuotedList
)

// PatternLineTemplates' indices of version 4's.
const (
	// Health checks apart from page views, so a rule can drop only them.
	lineHealth = 2 + iota
	lineAccessLogPrefixed
	lineEnvoyHealth
	lineGinHealth
	lineGin
)

var patternVersion4 = patternVersion{
	inputChars:    patternInputChars,
	first:         []int{ruleColours, ruleKlogHeader},
	lineTemplates: []int{lineHealth, 0, lineAccessLogPrefixed, lineEnvoyHealth, 1, lineGinHealth, lineGin},
	rules: []int{
		ruleJSONLevelName, ruleJSONLevelNumber, ruleJSONLevelled, ruleJSONError, ruleJSONText, ruleJSONTextPayload,
		ruleJSONTextDetail, ruleJSONTextLong, ruleJSONUnmark,
		ruleErrorName, ruleJSONStatus, ruleLogfmtLevel, ruleLogfmtStatus, ruleHealthRequestStatus, ruleRequestStatus,
		ruleURL, ruleHealthPathStatus, rulePathStatus, ruleHealthPath, rulePath,
		ruleMonthDate, ruleIPv6, ruleMAC, 0, 1, 2, 3, 4, ruleDuration, ruleOutcome, ruleBool,
		5, 6, 7, 8, 9, 10, 11, 12, 13,
		ruleRestoreEquals, ruleRestoreColon, ruleRestoreSpace, 14, 15,
		ruleSingleKey, ruleSingleQuoted, ruleRestoreSingle, ruleJSONList, ruleList, ruleNumberList, ruleQuotedList,
	},
}

// patternRuleNeed is what every match of a rule has: a byte, and what the
// check (if any) looks for.
type patternRuleNeed struct {
	char  byte
	check func(string) bool
}

// patternRuleNeeds let a line that lacks what a rule needs skip its scan:
// every log is hashed at ingest, on the shard's one goroutine, and the
// regexes were most of a worker's CPU. Skipping never changes a template
// (Test_MessagePattern_FastPathMatchesTheRegexes).
var patternRuleNeeds = []patternRuleNeed{
	{'-', hasUUIDDashes},
	{'-', hasDate},
	{'.', hasDottedDigits},
	{'0', has("0x", "0X")},
	{},
	{},
	{'@', nil},
	{},
	{'-', nil},
	{'"', nil},
	{'"', nil},
	{'"', nil},
	{'=', nil},
	{'=', nil},
	{'/', has("HTTP/")},
	{'"', hasQuoteAfterWord},

	ruleColours:             {'[', has("\x1b[", `\u001b[`)},
	ruleKlogHeader:          {'.', startsLikeKlog},
	ruleJSONLevelName:       {'"', has("\n  \"")},
	ruleJSONLevelNumber:     {'"', has("\n  \"")},
	ruleJSONLevelled:        {keptColon[0], nil},
	ruleJSONError:           {keptColon[0], nil},
	ruleJSONText:            {'{', has("{"+jsonOther, "{"+jsonError)},
	ruleJSONTextPayload:     {keptColon[0], nil},
	ruleJSONTextDetail:      {keptColon[0], nil},
	ruleJSONTextLong:        {keptColon[0], nil},
	ruleJSONUnmark:          {'{', has("{"+jsonOther, "{"+jsonError)},
	ruleErrorName:           {'"', has(`Error"`, `Exception"`)},
	ruleJSONStatus:          {'"', has(`tatus"`, `_code"`, `Code"`)},
	ruleLogfmtLevel:         {'=', has("level=", "lvl=", "severity=")},
	ruleLogfmtStatus:        {'=', has("tatus=", "_code=", "Code=")},
	ruleHealthRequestStatus: {'/', func(t string) bool { return hasMethodAndPath(t) && namesHealthPath(t) }},
	ruleRequestStatus:       {'"', has(" HTTP/")},
	ruleURL:                 {'/', has("://")},
	ruleHealthPathStatus:    {'/', func(t string) bool { return hasMethodAndPath(t) && namesHealthPath(t) }},
	rulePathStatus:          {'/', hasMethodAndPath},
	ruleHealthPath:          {'/', func(t string) bool { return hasMethodAndPath(t) && namesHealthPath(t) }},
	rulePath:                {'/', hasMethodAndPath},
	ruleMonthDate:           {':', hasMonth},
	ruleIPv6:                {':', hasColonGroups},
	ruleMAC:                 {':', hasMACColons},
	ruleDuration:            {0, hasCompoundDuration},
	ruleOutcome:             {'"', namesBool},
	ruleBool:                {':', namesBool},
	ruleRestoreEquals:       {keptEquals[0], nil},
	ruleRestoreColon:        {keptColon[0], nil},
	ruleRestoreSpace:        {keptSpace[0], nil},
	ruleSingleKey:           {'\'', nil},
	ruleSingleQuoted:        {'\'', nil},
	ruleRestoreSingle:       {keptQuote[0], nil},
	ruleJSONList:            {'[', hasListValue},
	ruleList:                {'[', hasList},
	ruleNumberList:          {',', has("<num>,")},
	ruleQuotedList:          {'\'', has("'<str>',")},
}

// lineTemplateNeeds: text a line template can't match without, so most
// lines skip its regex (patternRuleNeeds' reason).
var lineTemplateNeeds = []func(string) bool{
	has(`] "`),
	func(t string) bool { return strings.HasPrefix(t, "[") && strings.Contains(t, `] "`) },

	lineHealth:            func(t string) bool { return strings.Contains(t, `] "`) && isHealthLine(t) },
	lineAccessLogPrefixed: has(`] "`),
	lineEnvoyHealth: func(t string) bool {
		return strings.HasPrefix(t, "[") && strings.Contains(t, `] "`) && isHealthLine(t)
	},
	lineGinHealth: func(t string) bool { return strings.HasPrefix(t, "[GIN] ") && namesHealthPath(t) },
	lineGin:       func(t string) bool { return strings.HasPrefix(t, "[GIN] ") },
}

// byteSet tells which bytes a text has.
type byteSet [256]bool

func (set *byteSet) add(text string) {
	for i := 0; i < len(text); i++ {
		set[text[i]] = true
	}
}

// applyPatternRules runs the PatternRules at indices over pattern.
func applyPatternRules(pattern string, indices []int) string {
	if len(indices) == 0 {
		return pattern
	}
	// Kept complete below: a rule's result has no bytes but the text's and
	// its replacement's.
	var bytes byteSet
	bytes.add(pattern)
	// Text that already holds a mark (FIX messages use them) goes the slow way.
	marked := bytes[keptEquals[0]] || bytes[keptColon[0]] || bytes[keptSpace[0]] || bytes[keptQuote[0]]
	for _, i := range indices {
		if !marked && i >= ruleJSONLevelName && i <= ruleJSONUnmark {
			if i == ruleJSONLevelName && bytes['"'] && bytes['\n'] {
				pattern = keepJSONText(pattern)
				bytes.add(keptColon + "_<str>")
			}
			continue
		}
		rule, need := PatternRules[i], patternRuleNeeds[i]
		if need.char != 0 && !bytes[need.char] || need.check != nil && !need.check(pattern) {
			continue
		}
		before := pattern
		switch {
		case i == patternRuleLongHex:
			pattern = maskWords(pattern, rule.Replacement, isLongHex)
		case i == patternRuleNumber:
			pattern = maskNumbers(pattern)
		case i == patternRuleID:
			pattern = maskWords(pattern, rule.Replacement, isGeneratedID)
		case i == ruleURL:
			pattern = maskURLPaths(pattern)
		case strings.Contains(rule.Replacement, "${"):
			pattern = compiledPatternRules[i].ReplaceAllString(pattern, rule.Replacement)
		default:
			pattern = compiledPatternRules[i].ReplaceAllLiteralString(pattern, rule.Replacement)
		}
		if pattern != before {
			bytes.add(rule.Replacement)
		}
	}
	return pattern
}

// maskWords is a rule that replaces whole words (runs of ASCII letters,
// digits and underscores, as RE2's \w and \b see them), without the regex.
func maskWords(text, replacement string, matches func(word string) bool) string {
	var out strings.Builder
	last := 0
	for i := 0; i < len(text); {
		if !isWordByte(text[i]) {
			i++
			continue
		}
		start := i
		for i < len(text) && isWordByte(text[i]) {
			i++
		}
		if matches(text[start:i]) {
			if last == 0 {
				out.Grow(len(text))
			}
			out.WriteString(text[last:start])
			out.WriteString(replacement)
			last = i
		}
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	return out.String()
}

// isGeneratedID is the <id> rule: 6 or more characters with a digit.
func isGeneratedID(word string) bool {
	if len(word) < 6 {
		return false
	}
	for i := 0; i < len(word); i++ {
		if isDigit(word[i]) {
			return true
		}
	}
	return false
}

func isLongHex(word string) bool {
	if len(word) < 16 {
		return false
	}
	for i := 0; i < len(word); i++ {
		if !isHexByte(word[i]) {
			return false
		}
	}
	return true
}

// maskNumbers is the <num> rule without the regex: a number at a word's
// start, its decimals and a unit of up to three letters.
func maskNumbers(text string) string {
	var out strings.Builder
	last := 0
	for i := 0; i < len(text); {
		if !isWordByte(text[i]) {
			i++
			continue
		}
		start := i
		end, ok := numberEnd(text, start)
		if !ok {
			for i < len(text) && isWordByte(text[i]) {
				i++
			}
			continue
		}
		if last == 0 {
			out.Grow(len(text))
		}
		out.WriteString(text[last:start])
		out.WriteString(PatternRules[patternRuleNumber].Replacement)
		last, i = end, end
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	return out.String()
}

// numberEnd is where the number starting at start ends.
func numberEnd(text string, start int) (int, bool) {
	whole := skipDigits(text, start)
	if whole == start {
		return 0, false
	}
	if whole+1 < len(text) && text[whole] == '.' && isDigit(text[whole+1]) {
		if end, ok := unitEnd(text, skipDigits(text, whole+1)); ok {
			return end, true
		}
		return whole, true
	}
	return unitEnd(text, whole)
}

// unitEnd is the end of the up to three letters at i, if the word ends there.
func unitEnd(text string, i int) (int, bool) {
	end := i
	for end < len(text) && end < i+3 && isLetter(text[end]) {
		end++
	}
	return end, end == len(text) || !isWordByte(text[end])
}

func skipDigits(text string, i int) int {
	for i < len(text) && isDigit(text[i]) {
		i++
	}
	return i
}

// maskURLPaths is ruleURL without the regex.
func maskURLPaths(text string) string {
	var out strings.Builder
	last := 0
	for i := 0; ; {
		next := strings.Index(text[i:], "://")
		if next < 0 {
			break
		}
		start, host := i+next, i+next+len("://")
		for start > last && isWordByte(text[start-1]) {
			start--
		}
		path := host
		for path < len(text) && text[path] != '/' && !endsURL(text[path]) {
			path++
		}
		i = host
		if start > last && text[start-1] == '=' || !isURLScheme(text[start:host-len("://")]) ||
			path == host || path == len(text) || text[path] != '/' && text[path] != '?' {
			continue
		}
		out.WriteString(text[last:path])
		out.WriteString("/<path>")
		for path < len(text) && (text[path] == '?' || !endsURL(text[path])) {
			path++
		}
		last, i = path, path
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	return out.String()
}

func isURLScheme(word string) bool {
	switch word {
	case "http", "https", "ws", "wss", "s3", "gs":
		return true
	}
	return false
}

// endsURL: what can't be in a URL's host; of these a path has only "?".
func endsURL(b byte) bool {
	return isSpace(b) || strings.IndexByte(`?"'<>()`, b) >= 0
}

// keepJSONText is ruleJSONLevelName to ruleJSONUnmark at once, for text
// without marks.
func keepJSONText(text string) string {
	const lineStart = "\n  \""
	var out strings.Builder
	last, isError := 0, false
	for i := strings.Index(text, lineStart); i >= 0; {
		keyStart := i + len(lineStart)
		if key, ok := jsonKeyAt(text, keyStart); ok && isJSONLevelKey(key) {
			colon := keyStart + len(key) + 1
			if level := jsonLevelAt(text, colon+2); level != "" {
				out.WriteString(text[last:colon])
				out.WriteString(keptColon)
				if level[0] != '"' {
					out.WriteByte('_')
				}
				last = colon + 2
				isError = isError || isJSONErrorLevel(level)
			}
		}
		next := strings.Index(text[keyStart:], lineStart)
		if next < 0 {
			break
		}
		i = keyStart + next
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	text = out.String()
	if text[0] != '{' {
		return text
	}

	// The last such key: loggers' "msg" sorts after "event" and "message",
	// which then hold data.
	for i := strings.LastIndex(text, lineStart); i > 0; i = strings.LastIndex(text[:i], lineStart) {
		key, ok := jsonKeyAt(text, i+len(lineStart))
		if !ok || !isJSONTextKey(key) {
			continue
		}
		colon := i + len(lineStart) + len(key) + 1
		if !strings.HasPrefix(text[colon:], `: "`) {
			continue
		}
		kept, end := jsonTextValue(text, colon+3, isError)
		if kept == "" {
			return text[:colon] + ":<str>" + text[end:]
		}
		return text[:colon] + keptColon + kept + text[end:]
	}
	return text
}

// jsonTextValue is the part to keep, quotes included, of the JSON string
// whose content starts at start, and where the string ends; "" when none of
// it is.
func jsonTextValue(text string, start int, isError bool) (string, int) {
	i := start
	for i < len(text) && text[i] != '"' && !isPayloadStart(text[i:]) {
		i++
	}
	// With the opening quote, which is before start.
	kept, end, closed := text[start-1:i], i, i < len(text)
	if closed && text[i] != '"' {
		for end < len(text) && text[end] != '"' {
			if text[end] == '\\' {
				// The escaped character can be several bytes, none of them a quote.
				end++
			}
			end++
		}
		kept += "<str>"
		end = min(end, len(text))
	}
	if closed {
		end = min(end+1, len(text))
		if !isError {
			if detail := strings.Index(kept, ": "); detail >= 0 {
				kept = kept[:detail] + ": <str>"
			}
		}
	}
	if utf8.RuneCountInString(kept)-1 > maxKeptJSONText {
		return "", end
	}
	if !closed {
		return kept, end
	}
	return kept + `"`, end
}

// isPayloadStart: an escaped character, an object, or a list rather than a
// tag ("[worker] started").
func isPayloadStart(text string) bool {
	switch text[0] {
	case '\\', '{':
		return true
	case '[':
		for i := 1; i < len(text); i++ {
			switch c := text[i]; {
			case isWordByte(c) || strings.IndexByte(" .:/-", c) >= 0:
			default:
				return c != ']' && c != '"' && c != '\\'
			}
		}
	}
	return false
}

// jsonKeyAt is the key starting at start if ": " follows its closing quote.
func jsonKeyAt(text string, start int) (string, bool) {
	end := strings.IndexByte(text[start:], '"')
	if end < 0 || !strings.HasPrefix(text[start+end+1:], ": ") {
		return "", false
	}
	return text[start : start+end], true
}

// jsonLevelAt is the level name, quoted, or number that starts at start.
func jsonLevelAt(text string, start int) string {
	if start >= len(text) {
		return ""
	}
	if text[start] != '"' {
		if start+1 < len(text) && text[start] >= '1' && text[start] <= '6' && text[start+1] == '0' &&
			(start+2 == len(text) || !isWordByte(text[start+2])) {
			return text[start : start+2]
		}
		return ""
	}
	end := start + 1
	for end < len(text) && end <= start+13 && isLetter(text[end]) {
		end++
	}
	if end == start+1 || end == len(text) || text[end] != '"' {
		return ""
	}
	return text[start : end+1]
}

func isJSONLevelKey(key string) bool {
	switch key {
	case "@l", "@level", "Level", "LogLevel", "level", "levelname", "log.level", "log_level", "loglevel", "lvl",
		"severity", "severityText", "severity_text":
		return true
	}
	return false
}

func isJSONTextKey(key string) bool {
	switch key {
	case "@m", "@message", "@mt", "Message", "MessageTemplate", "event", "message", "msg":
		return true
	}
	return false
}

func isJSONErrorLevel(level string) bool {
	switch strings.ToLower(strings.Trim(level, `"`)) {
	case "50", "60", "alert", "crit", "critical", "emerg", "emergency", "err", "error", "fatal", "panic", "severe":
		return true
	}
	return false
}

func startsLikeKlog(text string) bool {
	return len(text) > 5 && strings.IndexByte("IWEF", text[0]) >= 0 && skipDigits(text, 1) == 5 && text[5] == ' '
}

// hasMethodAndPath: "GET /", with or without a quote before the path.
func hasMethodAndPath(text string) bool {
	for i := strings.IndexByte(text, '/'); i >= 0; {
		before := i
		if before > 0 && text[before-1] == '"' {
			before--
		}
		end := before
		for end > 0 && isSpace(text[end-1]) {
			end--
		}
		// The last letter of a method.
		if end < before && end > 2 && strings.IndexByte("THEDS", text[end-1]) >= 0 &&
			text[end-2] >= 'A' && text[end-2] <= 'Z' {
			return true
		}
		next := strings.IndexByte(text[i+1:], '/')
		if next < 0 {
			return false
		}
		i += 1 + next
	}
	return false
}

var namesHealthPath = has("health", "livez", "readyz", "liveness", "readiness", "/ping", "/-/ready")

var namesBool = has("true", "false", "null", "True", "False", "None")

func isHealthLine(text string) bool {
	return namesHealthPath(text) ||
		has("kube-probe/", "Health", "GoogleHC/", "Load Balancer Agent", "obzly-probe")(text)
}

// hasUUIDDashes: dashes as in 3f2b1c9e-8a7d-4e6f-9b0a-1c2d3e4f5a6b.
func hasUUIDDashes(text string) bool {
	for i := 8; i+15 < len(text); i++ {
		if text[i] == '-' && text[i+5] == '-' && text[i+10] == '-' && text[i+15] == '-' {
			return true
		}
	}
	return false
}

// hasDate: "1-02-1", inside 2021-02-13.
func hasDate(text string) bool {
	for i := 4; i+4 < len(text); i++ {
		if text[i] == '-' && text[i+3] == '-' && isDigit(text[i-1]) && isDigit(text[i+1]) {
			return true
		}
	}
	return false
}

// hasDottedDigits: "1.234.5.6", inside an IPv4 address.
func hasDottedDigits(text string) bool {
	dots := 0
	for i := 1; i+1 < len(text); i++ {
		switch {
		case text[i] == '.' && isDigit(text[i-1]) && isDigit(text[i+1]):
			if dots++; dots == 3 {
				return true
			}
		case !isDigit(text[i]):
			dots = 0
		}
	}
	return false
}

// hasQuoteAfterWord: a quote after a space that doesn't follow ":", "=" or
// another space, so not before a key or value of an indented JSON message.
func hasQuoteAfterWord(text string) bool {
	for i := 2; i < len(text); i++ {
		if text[i] == '"' && isSpace(text[i-1]) && !isSpace(text[i-2]) && text[i-2] != ':' && text[i-2] != '=' {
			return true
		}
	}
	return false
}

// hasMonth: a month's name, then a day or a year.
func hasMonth(text string) bool {
	for i := 0; i+5 < len(text); i++ {
		if c := text[i]; c < 'A' || c > 'S' || text[i+1] < 'a' || text[i+2] < 'a' {
			continue
		}
		switch text[i : i+3] {
		case "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec":
			end := i + 3
			for end < len(text) && text[end] >= 'a' && text[end] <= 'z' {
				end++
			}
			for end < len(text) && (text[end] == ' ' || text[end] == '/' || text[end] == '-') {
				end++
			}
			if end > i+3 && end < len(text) && isDigit(text[end]) {
				return true
			}
		}
	}
	return false
}

// hasColonGroups: "::", or eight groups of hex digits.
func hasColonGroups(text string) bool {
	colons := 0
	for i := 1; i < len(text); i++ {
		switch {
		case text[i] == ':':
			if text[i-1] == ':' && i > 1 && isHexByte(text[i-2]) {
				return true
			}
			if colons++; colons == 7 {
				return true
			}
		case !isHexByte(text[i]):
			colons = 0
		}
	}
	return false
}

func hasMACColons(text string) bool {
	for i := 2; i+14 < len(text); i++ {
		if text[i] == ':' && text[i+3] == ':' && text[i+6] == ':' && text[i+9] == ':' && text[i+12] == ':' {
			return true
		}
	}
	return false
}

// hasListValue: a "[" after a ":".
func hasListValue(text string) bool {
	for i := 1; i < len(text); i++ {
		if text[i] != '[' {
			continue
		}
		before := i - 1
		for before > 0 && isSpace(text[before]) {
			before--
		}
		if text[before] == ':' {
			return true
		}
	}
	return false
}

// hasList: a "[" with what a list's first item can start with.
func hasList(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] != '[' {
			continue
		}
		first := i + 1
		for first < len(text) && isSpace(text[first]) {
			first++
		}
		if first < len(text) && strings.IndexByte(`"<-tfn'`, text[first]) >= 0 {
			return true
		}
	}
	return false
}

// hasCompoundDuration: "1h2m", "2m3.5s" or "12.5µs".
func hasCompoundDuration(text string) bool {
	for i := 1; i+1 < len(text); i++ {
		switch text[i] {
		case 'd', 'h', 'm':
			if isDigit(text[i-1]) && isDigit(text[i+1]) {
				return true
			}
		case 0xc2, 0xce: // The first byte of both micro signs.
			if isDigit(text[i-1]) {
				return true
			}
		}
	}
	return false
}

// has reports whether a text contains one of pieces.
func has(pieces ...string) func(string) bool {
	return func(text string) bool {
		for _, piece := range pieces {
			if strings.Contains(text, piece) {
				return true
			}
		}
		return false
	}
}

func isWordByte(b byte) bool {
	return b == '_' || isDigit(b) || isLetter(b)
}

func isHexByte(b byte) bool {
	return isDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// isSpace is RE2's \s.
func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

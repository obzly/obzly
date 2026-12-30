package logs_core

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_MessagePattern_Version4_GivesTheExpectedTemplate(t *testing.T) {
	const page = `<ip> - - [<ts>] "GET <path>" 2xx`
	const check = `<ip> - - [<ts>] "GET <health>" 2xx`
	cases := map[string]string{
		// Kubernetes components: the date was in the first word.
		`E1229 23:59:59.123456       1 dns.go:153] "Nameserver limits exceeded"`: `E<ts> dns.go:<num>] "<str>"`,
		// Colours swallowed the level.
		"\x1b[32mINFO\x1b[0m Server listening on port 3000": "INFO Server listening on port <num>",
		"\x1b[1;31mERROR\x1b[0m Server stopped":             "ERROR Server stopped",
		// Status classes.
		`INFO:     203.0.113.7:51234 - "GET /orders/12 HTTP/1.1" 200 OK`:                        `INFO:     <ip> - "GET <path>" 2xx OK`,
		`INFO:     203.0.113.7:51234 - "GET /orders/12 HTTP/1.1" 500 Internal Server Error`:     `INFO:     <ip> - "GET <path>" 5xx Internal Server Error`,
		`[GIN] 2026/12/29 - 10:11:12 | 404 |  1.2ms |  203.0.113.7 | GET      "/orders/12"`:     `[GIN] <ts> | 4xx | GET <path>`,
		`GET /orders/12 503 1.234 ms - 15`:                                                      `GET <path> 5xx <num> ms - <num>`,
		`level=error msg="request done" method=GET path=/orders status=503`:                     `level=error msg="request done" method=<v> path=<v> status=5xx`,
		`request {"path":"/orders/12","status":404} done`:                                       `request {"path":<str>,"status": 4xx} done`,
		`203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET /orders/12 HTTP/1.1" 200 5`:          page,
		`203.0.113.7, 10.0.0.1 - - [29/Dec/2026:10:11:12 +0000] "GET /a HTTP/1.1" 200 5`:        page,
		`www.example.com:443 203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET / HTTP/1.1" 200`: page,
		// Health checks, by path or by who asks; a page called health is a page.
		`203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET /healthz HTTP/1.1" 200 5`:                                  check,
		`203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET /api/v1/health?full=1 HTTP/1.1" 200 5`:                     check,
		`203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET / HTTP/1.1" 200 5 "-" "kube-probe/1.33"`:                   check,
		`203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET / HTTP/1.1" 200 5 "-" "ELB-HealthChecker/2.0"`:             check,
		`203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET /blog/health HTTP/1.1" 200 5`:                              page,
		`203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET /a HTTP/1.1" 200 5 "https://example.com/healthz" "curl/8"`: page,
		`[2026-12-29T10:11:12.123Z] "GET /readyz HTTP/1.1" 503 - 0 2`:                                                 `[<ts>] "GET <health>" 5xx`,
		// URLs, addresses, dates, durations.
		`Fetching https://cdn.example.com/products/blue-scarf.webp`:                `Fetching https://cdn.example.com/<path>`,
		`Connection from [2001:db8::1:2]:443 and fe80::1 closed`:                   `Connection from [<ip>]:<num> and <ip> closed`,
		`DHCPACK to 02:42:ac:11:00:02 via eth0`:                                    `DHCPACK to <mac> via eth0`,
		`job finished in 1h2m3.5s, step 12.5µs`:                                    `job finished in <num>, step <num>`,
		`Certificate valid until Tue, 29 Dec 2026 10:11:12 GMT`:                    `Certificate valid until <ts>`,
		`Dec 29 10:11:12 host1 systemd[1]: Stopped`:                                `<ts> host1 systemd[<num>]: Stopped`,
		`seen 29/Dec/2026:10:11:12 +0000 last`:                                     `seen <ts> last`,
		`KeyError: 'blue-scarf'`:                                                   `KeyError: '<str>'`,
		`saved {'customer': 'Ada', 'paid': True}`:                                  `saved {'customer': '<str>', 'paid': <bool>}`,
		`don't retry and don't wait`:                                               `don't retry and don't wait`,
		`SELECT * FROM items WHERE id IN (1, 2, 3)`:                                `SELECT * FROM items WHERE id IN (<num>)`,
		`std::vector and Foo::bar`:                                                 `std::vector and Foo::bar`,
		`trace {"on":true,"off":null,"ok":false}`:                                  `trace {"on": <bool>,"off": <bool>,"ok": false}`,
		`failed {"type":"TimeoutError","name":"Ada"}`:                              `failed {"type": "TimeoutError","name":<str>}`,
		`{"level":50,"msg":"cannot reach redis","pid":7}`:                          "{\n  \"level\": 50,\n  \"msg\": \"cannot reach redis\",\n  \"pid\": <num>\n}",
		`{"level":"info","msg":"sent {\"city\":\"Contoso\"}"}`:                     "{\n  \"level\": \"info\",\n  \"msg\": \"sent <str>\"\n}",
		`{"level":"info","msg":"saved: Ada"}`:                                      "{\n  \"level\": \"info\",\n  \"msg\": \"saved: <str>\"\n}",
		`{"level":"error","msg":"save failed: no space left"}`:                     "{\n  \"level\": \"error\",\n  \"msg\": \"save failed: no space left\"\n}",
		`{"severity":"WARNING","message":"[worker] took 12 ms"}`:                   "{\n  \"message\": \"[worker] took <num> ms\",\n  \"severity\": \"WARNING\"\n}",
		`{"level":"info","message":"hello Ada","msg":"chat received"}`:             "{\n  \"level\": \"info\",\n  \"message\":<str>,\n  \"msg\": \"chat received\"\n}",
		`{"type":"chat","message":"hello Ada"}`:                                    "{\n  \"message\":<str>,\n  \"type\":<str>\n}",
		`{"level":"info","msg":"` + strings.Repeat("words of a person ", 8) + `"}`: "{\n  \"level\": \"info\",\n  \"msg\":<str>\n}",
		`{"user":{"level":"gold","msg":"hi"},"event":"signup"}`:                    "{\n  \"event\":<str>,\n  \"user\": {\n    \"level\":<str>,\n    \"msg\":<str>\n  }\n}",
	}
	for message, want := range cases {
		assert.Equal(t, want, MessagePatternOf(patternText(message), 4), message)
	}
}

// One template per kind of line, whatever its values are: each of these made
// a pattern per line, per user or per day before version 4, or would when a
// JSON message's text were kept as it is.
func Test_MessagePattern_Version4_WhenOnlyValuesDiffer_GivesOneTemplate(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	word := func() string {
		letters := make([]byte, 5+rng.Intn(6))
		for i := range letters {
			letters[i] = byte('a' + rng.Intn(26))
		}
		return string(letters)
	}
	hex := func(length int) string {
		digits := make([]byte, length)
		for i := range digits {
			digits[i] = "0123456789abcdef"[rng.Intn(16)]
		}
		return string(digits)
	}
	kinds := map[string]func() string{
		"klog": func() string {
			return fmt.Sprintf("I%02d%02d %02d:11:12.%06d %7d proxier.go:%d] Syncing",
				1+rng.Intn(12), 1+rng.Intn(28), rng.Intn(24), rng.Intn(1e6), rng.Intn(9999), rng.Intn(900))
		},
		"colours":  func() string { return fmt.Sprintf("\x1b[38;5;%dm[worker]\x1b[0m done", rng.Intn(255)) },
		"url":      func() string { return "Fetching https://cdn.example.com/" + word() + "/" + word() + "?q=" + word() },
		"path":     func() string { return fmt.Sprintf("GET /%s/%s 200 %dms", word(), word(), rng.Intn(900)) },
		"ipv6":     func() string { return "from 2001:db8:" + hex(4) + ":" + hex(3) + "::" + hex(2) },
		"mac":      func() string { return "lease to " + hex(2) + ":" + hex(2) + ":aa:0b:" + hex(2) + ":" + hex(2) },
		"duration": func() string { return fmt.Sprintf("took %dm%d.%ds", rng.Intn(60), rng.Intn(60), rng.Intn(999)) },
		"quoted":   func() string { return "KeyError: '" + word() + " " + word() + "'" },
		"tags":     func() string { return `saved {"tags":["` + word() + `","` + word() + `"]}` },
		"flags":    func() string { return fmt.Sprintf(`saved {"a":%t,"b":%t}`, rng.Intn(2) == 0, rng.Intn(2) == 0) },
		"rfc1123": func() string {
			return fmt.Sprintf("until Tue, %02d Dec 2026 %02d:11:12 GMT", 1+rng.Intn(28), rng.Intn(24))
		},
		"fixed msg": func() string { return `{"level":"info","msg":"user login","user":"` + word() + `"}` },
		"escaped JSON in msg": func() string {
			return `{"level":"info","msg":"sent {\"customer\":\"` + word() + `\",\"city\":\"` + word() + `\"}"}`
		},
		"escaped JSON in an error": func() string {
			return `{"level":"error","msg":"rejected: {\"customer\":\"` + word() + `\"}"}`
		},
		"list in msg":     func() string { return `{"level":"info","msg":"sync ['` + word() + `', '` + word() + `']"}` },
		"detail in msg":   func() string { return `{"level":"info","msg":"stored: ` + word() + ` ` + word() + `"}` },
		"long text":       func() string { return `{"level":"info","msg":"` + strings.Repeat(word()+" ", 30) + `"}` },
		"chat":            func() string { return `{"type":"chat","message":"` + word() + ` ` + word() + `"}` },
		"chat with level": func() string { return `{"level":"info","message":"` + word() + `","msg":"chat received"}` },
	}
	for name, line := range kinds {
		templates := map[string]bool{}
		for range 300 {
			templates[MessagePattern(line())] = true
		}
		assert.Len(t, templates, 1, "%s: %v", name, templates)
	}
}

func Test_MessagePattern_Version4_KeepsDifferentEventsApart(t *testing.T) {
	pairs := [][2]string{
		{`{"level":"info","msg":"user login"}`, `{"level":"info","msg":"cart updated"}`},
		{`{"level":"info","msg":"request done"}`, `{"level":"error","msg":"request done"}`},
		{`{"level":30,"msg":"done"}`, `{"level":50,"msg":"done"}`},
		{`{"level":"info","user":"a"}`, `{"level":"error","user":"a"}`},
		{`{"level":"error","msg":"save failed: refused"}`, `{"level":"error","msg":"save failed: timeout"}`},
		{`x {"error":{"type":"TimeoutError"}}`, `x {"error":{"type":"ValueError"}}`},
		{`x {"payment":"a","success":true}`, `x {"payment":"a","success":false}`},
		{`level=info msg="done"`, `level=error msg="done"`},
		{`GET /a 200 1ms`, `GET /a 500 1ms`},
		{`GET /healthz 200 1ms`, `GET /healthz 503 1ms`},
		{`GET /healthz 200 1ms`, `GET /orders 200 1ms`},
		{`{"path":"/a","status":200}`, `{"path":"/a","status":502}`},
	}
	for _, pair := range pairs {
		assert.NotEqual(t, PatternHash(pair[0]), PatternHash(pair[1]), "%s and %s", pair[0], pair[1])
	}
}

// Rules saved under any version still match.
func Test_PatternHashes_Version4Line_HasEveryVersionsHash(t *testing.T) {
	message := `[2026-12-29T10:11:12.123Z] "GET /healthz HTTP/1.1" 200 - 0`
	hashes := PatternHashes(message)
	assert.Equal(t, PatternHash(message), hashes[0])
	for version := 1; version <= PatternVersion; version++ {
		assert.Contains(t, hashes, PatternHashOf(MessagePatternOf(message, version)), "version %d", version)
	}
}

// Live Tail with a filter saved before version 4.
func Test_Matches_PatternHashOfAnEarlierVersion_FindsTheLog(t *testing.T) {
	log := &LogItem{Message: `level=info msg="cache warmed"`}
	old := PatternHashOf(MessagePatternOf(log.Message, 3))
	assert.NotEqual(t, old, log.PatternHash())
	for _, tc := range []struct {
		operator ConditionOperator
		value    any
		want     bool
	}{
		{ConditionOperatorEquals, old, true},
		{ConditionOperatorEquals, log.PatternHash(), true},
		{ConditionOperatorEquals, "0123456789ab", false},
		{ConditionOperatorIn, []any{"0123456789ab", old}, true},
		{ConditionOperatorNotEquals, old, false},
		{ConditionOperatorNotEquals, log.PatternHash(), false},
		{ConditionOperatorNotEquals, "0123456789ab", true},
		{ConditionOperatorNotIn, []any{old}, false},
		{ConditionOperatorNotIn, []any{"0123456789ab"}, true},
	} {
		got := Matches(&QueryNode{
			Type:      QueryNodeTypeCondition,
			Condition: &ConditionNode{Field: PatternHashField, Operator: tc.operator, Value: tc.value},
		}, log)
		assert.Equal(t, tc.want, got, "%s %v", tc.operator, tc.value)
	}
}

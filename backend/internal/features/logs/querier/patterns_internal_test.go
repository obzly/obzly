package logs_querier

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// patternCorpus exercises every rule in logs_core.PatternRules, their
// interactions (an IP next to a port, a timestamp that would otherwise be
// chopped into numbers), and the no-op cases (words with digits in them).
var patternCorpus = []string{
	// Version 3's line templates and quoted values.
	`203.0.113.7 - - [20/Nov/2026:05:03:27 +0000] "GET /products/blue-merino-scarf HTTP/1.1" 200 5123 "https://www.example.com/" "Mozilla/5.0 (X11; Linux x86_64)" 0.012`,
	`198.51.100.4 - jane [20/Nov/2026:05:03:28 +0000] "POST /api/v1/orders HTTP/2.0" 503 0 "-" "curl/8.11.0" 412 0.281 [shop-checkout-80] [] 10.42.0.7:8080 0 0.280 503 0f9c1e`,
	`[2026-11-20T05:03:27.123Z] "GET /healthz HTTP/1.1" 200 - 0 2 1 1 "-" "kube-probe/1.33" "4bf92f35" "checkout:8080" "10.42.0.9:8080"`,
	"192.0.2.1 - - [20/Nov/2026:05:03:29 +0000] \"GET / HTTP/1.1\" 404 0\nsecond line 42",
	`Cache miss for product "Alpine Denim Scarf" in category "Footwear"`,
	`{"a": "b", "c": 1, "d": "e f"} and "quoted at the end"`,
	`level=info msg="payment authorized" note="x" said "hello" "there"`,
	`"leading quote" then text`,
	// Past PatternMaxChars (code points, multi-byte ones included): both
	// engines template the same first 1024 characters.
	strings.Repeat("é", 1000) + " id 12345 " + strings.Repeat("x", 600) + " tail 999",
	`192.168.67.250 - - [10/Feb/2026 14:48:12] "GET /convert?from=USD&to=GBP HTTP/1.1" 200 -`,
	`192.168.68.44:8080 - - [10/Feb/2026 14:48:06] "GET /healthz/live HTTP/1.1" 200 -`,
	`Converting currency`,
	`request 3f2b1c9e-8a7d-4e6f-9b0a-1c2d3e4f5a6b took 12.5ms`,
	`2026-09-23T02:01:19.599Z level=info msg="flushed segment" rows=1042`,
	`2026-09-23 02:01:19,599+02:00 flushed`,
	`trace 4bf92f3577b34da6a3ce929d0e0e4736 span 00f067aa0ba902b7`,
	`pointer 0xDEADbeef freed`,
	`v2 api upgraded to k8s 1.31 on node ip-10-0-1-5`,
	`user_42 logged in`,
	``,
	`ünïcödé 123 ✓`,
	// Version 2 rules.
	`order received: {"orderId":"ORD7731X","customer":{"name":"Ada Lovelace","email":"ada@example.com","city":"Contoso"},"status":"PAYMENT_PENDING","items":2}`,
	`mail sent to j***9@f****.example.com`,
	`route plan_2D_Gold to merchant CTSOMRC042 denied`,
	`pod checkout-7d6d9469c8-x6vd2 restarted`,
	`convert fromCurrency=EUR toCurrency=USD amount=104.41 psp=fabrikam-acquiring method=POST`,
	`{"action": "QUERY_DONE", "detail": "took long`,
	strings.Repeat("a", 30) + ` {"note":"` + strings.Repeat("free text ", 500) + `"} end`,
	// Version 4's: JSON messages as ingest indents them.
	"{\n  \"level\": \"info\",\n  \"msg\": \"user login\",\n  \"user\": \"ada\"\n}",
	"{\n  \"level\": 50,\n  \"msg\": \"cannot reach redis: connection refused\",\n  \"pid\": 1\n}",
	"{\n  \"level\": 30,\n  \"msg\": \"job 12 done: ada@example.com\"\n}",
	"{\n  \"level\": \"info\",\n  \"message\": \"payload {\\\"id\\\":1}\",\n  \"msg\": \"sent \\\"it\\\" {\"\n}",
	"{\n  \"level\": \"warn\",\n  \"msg\": \"ids [1, 2] and [worker] tag\"\n}",
	"{\n  \"level\": \"info\",\n  \"msg\": \"[worker] started\"\n}",
	"{\n  \"level\": \"info\",\n  \"msg\": \"" + strings.Repeat("é", 121) + "\"\n}",
	"{\n  \"level\": \"info\",\n  \"msg\": \"" + strings.Repeat("word ", 1700),
	"{\n  \"level\": \"info\x1d\",\n  \"msg\": \"marks \x1c \x1e \x1f\"\n}",
	"8=FIX.4.2\x1c35=D\x1d49=A\x1e56=B\x1flevel=info",
	"{\n  \"cached\": true,\n  \"error\": {\n    \"type\": \"TimeoutError\"\n  },\n  \"none\": null,\n  \"ok\": false,\n  \"status\": 502,\n  \"tags\": [\n    \"a\",\n    \"b c\"\n  ]\n}",
	`saved {"http.status_code":"404","list":[],"ids":[1, 2],"response_code": 200}`,
	"\x1b[32mINFO\x1b[0m listening on 8080", `\u001b[1;31mERROR\u001b[0m failed`,
	"E1229 23:59:59.123456   12345 dns.go:153] \"Nameserver limits exceeded\" err=\"x\"",
	`203.0.113.7, 10.0.0.1 - - [29/Dec/2026:10:11:12 +0000] "GET /a?b=1 HTTP/1.1" 404 5 "-" "UA"`,
	`shop.example.com:443 203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET /healthz HTTP/1.1" 200 5 "-" "UA"`,
	`203.0.113.7 - - [29/Dec/2026:10:11:12 +0000] "GET / HTTP/1.1" 503 5 "-" "ELB-HealthChecker/2.0"`,
	`[GIN] 2026/12/29 - 10:11:12 | 200 |  1.234ms |  203.0.113.7 | GET      "/api/health"`,
	`[GIN] 2026/12/29 - 10:11:12 | 500 |  1.234ms |  203.0.113.7 | POST     "/orders/12"`,
	`INFO:     203.0.113.7:51234 - "GET /orders/12 HTTP/1.1" 500 Internal Server Error`,
	`INFO:     203.0.113.7:51234 - "GET /livez HTTP/1.1" 200 OK`,
	`GET /orders/12 404 1.2 ms - 15`, `GET /ping 200 1.2 ms`, `Started GET "/orders/12" for 203.0.113.7`, `POST /-/ready done`,
	`level=error method=GET path=/a status=503 took=1m2.5s code="200"`,
	`fetch https://api.example.com/v1/orders/12?x=1 url=https://example.com/a (ws://b/c) s3://bucket/key`,
	`at Tue, 29 Dec 2026 10:11:12 GMT and Dec 29 10:11:12 and Mon Dec 29 10:11:12 UTC 2026, 29/Dec/2026:10:11:12 +0000`,
	`from 2001:db8::1 fe80::aa:1%eth0 [fd00::]:80 2001:db8:0:0:1:2:3:4 mac aa:bb:cc:dd:ee:ff std::vector 10:11:12`,
	`took 1h2m3.5s and 12.5µs and 3μs, 2d4h, 5m`,
	`user 'ada' has {'name': 'Ada', 'on': True, 'x': None} but don't 'quote`,
	`IN (1, 2, 3) and ('a', 'b') or [1, -2] ["a", "b"] [x] []`,
}

// Test_PatternTemplate_AgreesWithDuckDB guards against drift between the Go
// pattern (Live Tail) and the DuckDB one (stored search): a pattern_hash filter
// must match the same logs in both.
func Test_PatternTemplate_AgreesWithDuckDB(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	expression := logs_core.PatternTemplateSQL("m") + ", " + logs_core.PatternHashSQL("m")
	for _, message := range patternCorpus {
		var sqlTemplate, sqlHash string
		row := db.QueryRow(
			"SELECT "+expression+" FROM (SELECT ?::VARCHAR AS m)",
			message,
		)
		require.NoError(t, row.Scan(&sqlTemplate, &sqlHash), message)

		assert.Equal(t, logs_core.MessagePattern(message), sqlTemplate, "template of %q", message)
		assert.Equal(t, logs_core.PatternHash(message), sqlHash, "hash of %q", message)
	}
}

func Test_MessagePattern_MasksVariableParts(t *testing.T) {
	cases := map[string]string{
		`192.168.67.250 - - [10/Feb/2026 14:48:12] "GET /convert?from=USD&to=GBP HTTP/1.1" 200 -`: `<ip> - - [<ts>] "GET <path>" 2xx`,
		`request 3f2b1c9e-8a7d-4e6f-9b0a-1c2d3e4f5a6b took 12.5ms`:                                `request <uuid> took <num>`,
		`2026-09-23T02:01:19.599Z level=info rows=1042`:                                           `<ts> level=info rows=<num>`,
		`trace 4bf92f3577b34da6a3ce929d0e0e4736 span 00f067aa0ba902b7`:                            `trace <hex> span <hex>`,
		`pointer 0xDEADbeef freed`:                                                                `pointer <hex> freed`,
		`user_42 logged in`:                                                                       `<id> logged in`,
		`order received: {"orderId":"ORD7731X","customer":{"name":"Ada Lovelace","email":"ada@example.com"},"status":"PAYMENT_PENDING"}`: `order received: {"orderId":<str>,"customer":{"name":<str>,"email":<str>},"status":"PAYMENT_PENDING"}`,
		`mail sent to j***9@f****.example.com`:                                                         `mail sent to <email>`,
		`route plan_2D_Gold to merchant CTSOMRC042 denied`:                                             `route <id> to merchant <id> denied`,
		`pod checkout-7d6d9469c8-x6vd2 restarted`:                                                      `pod checkout-<id>-<pod> restarted`,
		`convert fromCurrency=EUR amount=104.41 psp=fabrikam-acquiring method=POST code=CARD_DECLINED`: `convert fromCurrency=<v> amount=<num> psp=<v> method=<v> code=CARD_DECLINED`,
	}
	for message, want := range cases {
		assert.Equal(t, want, logs_core.MessagePattern(message), message)
	}

	// Durations with a unit collapse too.
	assert.Equal(t, logs_core.PatternHash("took 12.5ms"), logs_core.PatternHash("took 3s"))

	// Two lines differing only in their variable parts share a pattern.
	assert.Equal(t,
		logs_core.PatternHash(`192.168.67.250 - - [10/Feb/2026 14:48:12] "GET /healthz/live HTTP/1.1" 200 -`),
		logs_core.PatternHash(`10.0.0.9 - - [11/Feb/2026 09:01:59] "GET /healthz/ready HTTP/1.1" 204 -`),
	)
}

func Test_MessagePattern_WhenNoVersionChangesIt_KeepsTheVersion1Hash(t *testing.T) {
	before := reachEveryPatternVersion(t)
	for _, message := range []string{
		`2026-11-19 19:55:58 - DB query initiated`,
		`at org.example.web.Filter.doFilter(Filter.java:110)`,
		`request 3f2b1c9e-8a7d-4e6f-9b0a-1c2d3e4f5a6b took 12.5ms`,
	} {
		assert.False(t, logs_core.PatternRegrouped(message, before), message)
		assert.Equal(t, logs_core.PatternHashOf(logs_core.MessagePatternOf(message, 1)), logs_core.PatternHash(message), message)
		assert.Equal(t, []string{logs_core.PatternHash(message)}, logs_core.PatternHashes(message), message)
	}
}

func Test_MessagePattern_WhenValuesDiffer_GroupsVersion2Lines(t *testing.T) {
	before := reachEveryPatternVersion(t)
	// Lines that differ in names, IDs and JSON values: one pattern each in
	// version 1, one between them in version 2.
	lines := []string{
		`order received: {"orderId":"ORD7731X","customer":{"name":"Ada Lovelace","city":"Contoso"},"status":"PAYMENT_PENDING"}`,
		`order received: {"orderId":"ORD9020Q","customer":{"name":"Grace Hopper","city":"Fabrikam"},"status":"PAYMENT_PENDING"}`,
	}
	assert.NotEqual(t, logs_core.PatternHashOf(logs_core.MessagePatternOf(lines[0], 1)),
		logs_core.PatternHashOf(logs_core.MessagePatternOf(lines[1], 1)))
	assert.Equal(t, logs_core.PatternHash(lines[0]), logs_core.PatternHash(lines[1]))
	assert.True(t, logs_core.PatternRegrouped(lines[0], before))
	assert.Len(t, logs_core.PatternHashes(lines[0]), 2)

	// Upper-case constants still tell kinds apart.
	assert.NotEqual(t,
		logs_core.PatternHash(`{"action": "QUERY_STARTED", "host": "worker-a"}`),
		logs_core.PatternHash(`{"action": "QUERY_DONE", "host": "worker-b"}`))
}

func Test_MessagePattern_WhenMessagesPassTheLimit_CutsAfterMasking(t *testing.T) {
	// Values of different lengths before the cut no longer move it.
	body := func(name string) string {
		return `{"customer":"` + name + `",` + strings.Repeat(`"k":"some value",`, 80) + `"end":"x"}`
	}
	short, long := body("Al"), body(strings.Repeat("Bartholomew ", 20))
	require.Greater(t, len(short), logs_core.PatternMaxChars)
	assert.Equal(t, logs_core.PatternHash(short), logs_core.PatternHash(long))
	assert.LessOrEqual(t, len([]rune(logs_core.MessagePattern(long))), logs_core.PatternMaxChars)
}

func Test_WithoutRegrouped_DropsRegroupedNewAndRetiredDroppedPatterns(t *testing.T) {
	before := reachEveryPatternVersion(t)
	regrouped := `order placed {"customer":"Ada Lovelace"}`
	steady := `cache warmed in <num> ms`
	grown := []logs_core.PatternChangeDTO{
		{Hash: logs_core.PatternHash(regrouped), Sample: regrouped, Change: logs_core.PatternChangeNew},
		{Hash: logs_core.PatternHash(steady), Sample: steady, Change: logs_core.PatternChangeNew},
		{Hash: logs_core.PatternHash(regrouped), Sample: regrouped, Change: logs_core.PatternChangeSpike},
		{Hash: "0123456789ab", Change: logs_core.PatternChangeNew},
	}
	falling := []logs_core.PatternChangeDTO{
		// Stored under version 1: its logs have another hash now.
		{Hash: logs_core.PatternHashOf(logs_core.MessagePatternOf(regrouped, 1)), Sample: regrouped},
		{Hash: logs_core.PatternHash(steady), Sample: steady},
	}

	keptGrown, keptFalling := withoutRegrouped(grown, falling, before)

	assert.Equal(t, []string{steady, regrouped, ""}, []string{
		keptGrown[0].Sample, keptGrown[1].Sample, keptGrown[2].Sample,
	}, "the regrouped new pattern goes; a spike and a change without a sample stay")
	require.Len(t, keptFalling, 1)
	assert.Equal(t, steady, keptFalling[0].Sample)
}

// reachEveryPatternVersion records versions 2 to 4 as started within a day and
// returns a baseline start before them.
func reachEveryPatternVersion(t *testing.T) time.Time {
	t.Helper()
	now := time.Now().UTC()
	logs_core.SetPatternVersionStartsForTest(map[int]time.Time{2: now.Add(-24 * time.Hour), 3: now.Add(-time.Hour), 4: now.Add(-30 * time.Minute)})
	t.Cleanup(func() { logs_core.SetPatternVersionSinceForTest(time.Time{}) })
	return now.Add(-48 * time.Hour)
}

func Test_MessagePattern_Version3_AccessLogsKeepMethodAndStatusClass(t *testing.T) {
	cases := map[string]string{
		`203.0.113.7 - - [20/Nov/2026:05:03:27 +0000] "GET /products/blue-merino-scarf HTTP/1.1" 200 5123 "https://www.example.com/" "Mozilla/5.0 (X11; Linux x86_64)" 0.012`:       `<ip> - - [<ts>] "GET <path>" 2xx`,
		`198.51.100.4 - jane [20/Nov/2026:05:03:28 +0000] "POST /api/v1/orders HTTP/2.0" 503 0 "-" "curl/8.11.0" 412 0.281 [shop-checkout-80] [] 10.42.0.7:8080 0 0.280 503 0f9c1e`: `<ip> - - [<ts>] "POST <path>" 5xx`,
		`[2026-11-20T05:03:27.123Z] "GET /healthz HTTP/1.1" 200 - 0 2 1 1 "-" "kube-probe/1.33" "4bf92f35" "checkout:8080" "10.42.0.9:8080"`:                                        `[<ts>] "GET <path>" 2xx`,
	}
	for message, want := range cases {
		assert.Equal(t, want, logs_core.MessagePatternOf(message, 3), message)
	}
	// Another path, size, referrer and agent: the same pattern; another
	// status class: another.
	same := `192.0.2.55 - - [21/Nov/2026:22:48:51 +0000] "GET /images/urban-leather-scarf.webp HTTP/1.1" 204 4140 "-" "curl/8.11.0" 0.260`
	assert.Equal(t, logs_core.PatternHash(same),
		logs_core.PatternHash(`198.51.100.98 - - [21/Nov/2026:22:49:12 +0000] "GET /products/ember-merino-scarf HTTP/1.1" 200 4253 "https://search.example.net/?q=contoso" "Mozilla/5.0 (compatible; ContosoBot/2.1)" 1.090`))
	assert.NotEqual(t, logs_core.PatternHash(same),
		logs_core.PatternHash(`192.0.2.55 - - [21/Nov/2026:22:48:51 +0000] "GET /images/urban-leather-scarf.webp HTTP/1.1" 404 4140 "-" "curl/8.11.0" 0.260`))
}

func Test_MessagePattern_Version3_MasksQuotedValuesButNotJSONKeys(t *testing.T) {
	cases := map[string]string{
		`Cache miss for product "Alpine Denim Scarf" in category "Footwear"`: `Cache miss for product "<str>" in category "<str>"`,
		`{"a": "b", "c": 1, "d": "e f"}`:                                     `{"a":<str>, "c": <num>, "d":<str>}`,
		`retry "took 12 ms" for "GET /x HTTP/1.1" after "x"`:                 `retry "took <num> ms" for "GET <path>" after "<str>"`,
		`level=info msg="payment authorized" said "hello"`:                   `level=<v> msg="payment authorized" said "<str>"`,
	}
	for message, want := range cases {
		assert.Equal(t, want, logs_core.MessagePatternOf(message, 3), message)
	}
	assert.Equal(t,
		logs_core.PatternHash(`Cache miss for product "Alpine Denim Scarf" in category "Footwear"`),
		logs_core.PatternHash(`Cache miss for product "Linen Cotton Scarf" in category "Winter Accessories"`))
}

// A line version 3 regrouped keeps its version 2 and 1 hashes in
// PatternHashes, so rules saved before still match; it counts as regrouped
// against a baseline from before version 3, not against a later one.
func Test_PatternHashes_Version3Line_HasEveryVersionsHash(t *testing.T) {
	before := reachEveryPatternVersion(t)
	message := `Cache miss for product "Alpine Denim Scarf" in category "Footwear"`

	hashes := logs_core.PatternHashes(message)

	assert.Equal(t, []string{
		logs_core.PatternHash(message), logs_core.PatternHashOf(logs_core.MessagePatternOf(message, 2)),
	}, hashes, "versions 1 and 2 agree on it")
	assert.True(t, logs_core.PatternRegrouped(message, before))
	assert.False(t, logs_core.PatternRegrouped(message, time.Now().UTC()))
}

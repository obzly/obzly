package webanalytics

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_Scan_ForCommonFormatsWithoutACollectorPattern_CountsThemWithTheirPage(t *testing.T) {
	const edgeUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/605.1.15 Version/17.0 Safari/605.1.15"
	cases := []struct {
		name    string
		message string
		fields  map[string]any
		dialect string
		page    string
		// durationBucket is the histogram bucket (-1: no duration logged).
		durationBucket int
		noUA           bool
	}{
		{"envoy text", `[2026-11-18T10:00:00.000Z] "GET /cart?x=1 HTTP/2" 200 - 0 512 12 11 "198.51.100.7" "` + edgeUA +
			`" "8a1c" "shop.example.com" "10.0.0.9:8080"`, nil, "Envoy (text)", "/cart", 4, false},
		{"apache vhost_combined", `shop.example.com:443 198.51.100.7 - - [18/Nov/2026:10:00:00 +0000] "GET /cart HTTP/1.1" ` +
			`200 512 "-" "` + edgeUA + `"`, nil, "combined (text)", "/cart", -1, false},
		{"nginx json request", `{"remote_addr":"198.51.100.7","request":"GET /cart?x=1 HTTP/1.1","status":"200",` +
			`"http_user_agent":"` + edgeUA + `"}`, nil, "", "/cart", -1, false},
		{"nginx json uri", "", map[string]any{"remote_addr": "198.51.100.7", "request_method": "GET", "uri": "/cart",
			"status": "200", "http_user_agent": edgeUA}, "", "/cart", -1, false},
		{"node url and statusCode", `{"level":"info","method":"GET","url":"https://shop.example.com/cart?a=b",` +
			`"statusCode":200,"responseTime":12}`, nil, "", "/cart", 4, true},
		{"pino", `{"level":30,"req":{"method":"GET","url":"/cart","headers":{"user-agent":"` + edgeUA + `"},` +
			`"remoteAddress":"198.51.100.7"},"res":{"statusCode":200},"responseTime":12}`, nil, "", "/cart", 4, false},
		{"caddy json", `{"request":{"remote_ip":"198.51.100.7","method":"GET","uri":"/cart","host":"shop.example.com",` +
			`"headers":{"User-Agent":["` + edgeUA + `"]}},"status":200,"duration":0.250}`, nil, "", "/cart", 8, false},
		{"text status next to a number", `{"status":"ok","status_code":200,"method":"GET","path":"/cart"}`, nil, "",
			"/cart", -1, true},
		{"generated haproxy pattern", "", map[string]any{"remote_addr": "198.51.100.7", "method": "GET", "path": "/cart",
			"protocol": "HTTP/1.1", "status": "200", "bytes_sent": "512", "duration_ms": "12"}, "", "/cart", 4, true},
		{"raw traefik json", `{"ClientHost":"198.51.100.7","RequestMethod":"GET","RequestPath":"/cart",` +
			`"DownstreamStatus":200,"Duration":12000000,"request_User-Agent":"` + edgeUA + `"}`, nil, "", "/cart", 4,
			false},
	}
	projectID := uuid.New()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	for i, c := range cases {
		fields := map[string]any{"service_name": fmt.Sprintf("format-%d", i), "host_name": "web-1"}
		for name, value := range c.fields {
			fields[name] = value
		}
		storeLogs(t, projectID, accessLog(hour.Add(time.Duration(i+1)*time.Minute), c.message, fields))
	}

	result := scanHour(t, projectID, hour, scanOptions{ipMode: ipModeTruncate, excludeBots: true,
		staticExtensions: defaultStaticExtensions})
	result.finish(nil, true)

	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			identity := fmt.Sprintf("service\n\nformat-%d\nweb-1", i)
			totals := totalsFor(t, result, identity)
			assert.Equal(t, int64(1), totals.requests)
			assert.Equal(t, int64(1), totals.s2)
			assert.Contains(t, keysFor(result, identity)[dimPage], c.page)
			if c.dialect != "" {
				assert.Equal(t, c.dialect, decodeFormat(totals.format).Dialect)
			}
			if !c.noUA {
				assert.Contains(t, keysFor(result, identity)[dimBrowser], "Safari")
			}
			for bucket, count := range totals.hist {
				want := int64(0)
				if bucket == c.durationBucket {
					want = 1
				}
				assert.Equal(t, want, count, "duration bucket %d", bucket)
			}
		})
	}
}

func Test_Scan_WithDurationsInSeconds_TellsThemFromMilliseconds(t *testing.T) {
	projectID := uuid.New()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	request := func(service string, extra map[string]any) map[string]any {
		fields := map[string]any{"service_name": service, "host_name": "web-1", "cs_method": "GET",
			"cs_uri_stem": "/a", "sc_status": "200"}
		for name, value := range extra {
			fields[name] = value
		}
		return fields
	}
	storeLogs(t, projectID,
		accessLog(hour.Add(time.Minute), "", request("cloudfront",
			map[string]any{"time_taken": "0.250", "x_edge_location": "FRA2"})),
		accessLog(hour.Add(2*time.Minute), "", request("cloudfront-whole",
			map[string]any{"time_taken": "2", "x_edge_location": "FRA2"})),
		accessLog(hour.Add(3*time.Minute), "", request("iis", map[string]any{"time_taken": "250"})),
		accessLog(hour.Add(4*time.Minute), "", request("caddy",
			map[string]any{"duration": "0.250", "request_remote_ip": "198.51.100.7"})),
		accessLog(hour.Add(5*time.Minute), "", request("other", map[string]any{"duration": "250"})),
	)

	result := scanHour(t, projectID, hour, scanOptions{ipMode: ipModeTruncate})

	for service, bucket := range map[string]int{"cloudfront": 8, "cloudfront-whole": 14, "iis": 8, "caddy": 8,
		"other": 8} {
		assert.Equal(t, int64(1), totalsFor(t, result, "service\n\n"+service+"\nweb-1").hist[bucket], service)
	}
}

func Test_Scan_BehindALoadBalancer_TakesTheForwardedAddressOnlyFromAPrivateConnection(t *testing.T) {
	projectID := uuid.New()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	at := hour.Add(time.Minute)
	forwarded := func(service, connection, value string) map[string]any {
		fields := map[string]any{"service_name": service, "host_name": "web-1", "remote_addr": connection,
			"method": "GET", "path": "/", "status": "200", "user_agent": chromeUA}
		if value != "" {
			fields["http_x_forwarded_for"] = value
		}
		return fields
	}
	for visitor := range 5 {
		line := fmt.Sprintf(`10.0.3.%d - - [18/Nov/2026:10:00:00 +0000] "GET / HTTP/1.1" 200 512 "-" "%s" "203.0.%d.9"`,
			visitor, chromeUA, visitor)
		storeLogs(t, projectID, accessLog(at, line, map[string]any{"service_name": "nginx-main", "host_name": "web-1"}))
	}
	storeLogs(t, projectID,
		accessLog(at, "", forwarded("private", "10.0.3.7", "198.51.100.7")),
		// The visitor sent a made-up first address; the balancer added the real one.
		accessLog(at, "", forwarded("spoofed-list", "10.0.3.7", "192.0.2.66, 198.51.100.7, 10.1.1.1")),
		accessLog(at, "", forwarded("public", "203.0.113.5", "198.51.100.7")),
		accessLog(at, "", forwarded("ipv6", "fd00:1::7", "2001:db8:85a3::7")),
		accessLog(at, "", forwarded("garbage", "10.0.3.7", "unknown, <script>")),
		accessLog(at, "", forwarded("internal", "10.0.3.7", "")),
		accessLog(at, "", map[string]any{"service_name": "envoy", "host_name": "web-1",
			"downstream_remote_address": "10.0.3.7:4411", "x_forwarded_for": "198.51.100.7", "method": "GET", "path": "/",
			"response_code": "200"}),
	)

	result := scanHour(t, projectID, hour, scanOptions{ipMode: ipModeTruncate})

	for service, prefix := range map[string]string{
		"private": "198.51.100.0/24", "spoofed-list": "198.51.100.0/24", "public": "203.0.113.0/24",
		"ipv6": "2001:db8:85a3::/48", "garbage": "10.0.3.0/24", "internal": "10.0.3.0/24", "envoy": "198.51.100.0/24",
	} {
		addresses := keysFor(result, "service\n\n"+service+"\nweb-1")[dimIP]
		require.Len(t, addresses, 1, service)
		assert.Contains(t, addresses, prefix, service)
	}
	nginx := totalsFor(t, result, "service\n\nnginx-main\nweb-1")
	assert.Equal(t, int64(5), nginx.visitors.Estimate(), "each forwarded address is a visitor")
	assert.False(t, decodeFormat(nginx.format).Private)
	assert.True(t, decodeFormat(totalsFor(t, result, "service\n\ninternal\nweb-1").format).Private,
		"private addresses and nothing forwarded: the picker says so")
}

func Test_Scan_Pages_ListWhatVisitorsOpenedAndCountsPageViews(t *testing.T) {
	projectID := uuid.New()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	at := hour.Add(time.Minute)
	request := func(method, path, status, userAgent string) map[string]any {
		return map[string]any{"service_name": "nginx", "host_name": "web-1", "remote_addr": "198.51.100.7",
			"method": method, "path": path, "status": status, "user_agent": userAgent}
	}
	storeLogs(t, projectID,
		accessLog(at, "", request("GET", "/opened", "200", chromeUA)),
		accessLog(at, "", request("GET", "/cached", "304", chromeUA)),
		accessLog(at, "", request("GET", "/broken", "500", chromeUA)),
		accessLog(at, "", request("GET", "/moved", "301", chromeUA)),
		accessLog(at, "", request("GET", "/wp-login.php", "404", chromeUA)),
		accessLog(at, "", request("POST", "/charges", "200", chromeUA)),
		accessLog(at, "", request("GET", "/app.css", "200", chromeUA)),
		accessLog(at, "", request("GET", "/health", "200", "ELB-HealthChecker/2.0")),
	)

	result := scanHour(t, projectID, hour, scanOptions{ipMode: ipModeTruncate, excludeBots: true,
		staticExtensions: defaultStaticExtensions})
	result.finish(nil, true)

	var pages []string
	for page := range keysFor(result, "service\n\nnginx\nweb-1")[dimPage] {
		pages = append(pages, page)
	}
	assert.ElementsMatch(t, []string{"/opened", "/cached", "/broken"}, pages, "failures stay, for the 5xx column")
	totals := totalsFor(t, result, "service\n\nnginx\nweb-1")
	assert.Equal(t, int64(2), totals.pageViews, "/opened and /cached")
	assert.Equal(t, int64(8), totals.requests)
}

func Test_Scan_PathsWithPersonalParts_GroupThemInPagesAndNotFound(t *testing.T) {
	projectID := uuid.New()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	paths := map[string]string{
		"/reset/eyJhbGciOiJub25lIn0.eyJzdWIiOiIxIn0.c2ln":     "/reset/:id",
		"/u/jane.doe@example.com/profile":                     "/u/:id/profile",
		"/u/jane.doe%40example.com":                           "/u/:id",
		"/orders/01ARZ3NDEKTSV4RRFFQ69G5FAV":                  "/orders/:id",
		"/share/aB3dE5fG7hJ9kL1mN3pQ":                         "/share/:id",
		"/cart;jsessionid=AB12CD34":                           "/cart",
		"/login%3Ftoken=secret":                               "/login",
		"/blog/how-to-plan-your-2027-budget-with-Contoso":     "/blog/how-to-plan-your-2027-budget-with-Contoso",
		"/docs/getting-started":                               "/docs/getting-started",
		"/files/0123456789abcdef0123456789abcdef/12/34/thumb": "/files/:id/:id/:id/thumb",
		"/": "/",
	}
	i := 0
	for path := range paths {
		i++
		at := hour.Add(time.Duration(i) * time.Minute)
		storeLogs(t, projectID, accessLog(at, "", nginxRequest("198.51.100.7", path, "200", "ok")),
			accessLog(at, "", nginxRequest("198.51.100.7", path, "404", "missing")))
	}

	result := scanHour(t, projectID, hour, scanOptions{ipMode: ipModeTruncate})

	pages := keysFor(result, "service\n\nnginx\nok")[dimPage]
	missing := keysFor(result, "service\n\nnginx\nmissing")[dimNotFound]
	for path, want := range paths {
		assert.Contains(t, pages, want, path)
		assert.Contains(t, missing, want, path)
	}
	assert.Len(t, pages, len(paths), "nothing else is listed")
}

func Test_Scan_HealthChecksAndCrawlers_AreNotVisitorsAndAreListedByName(t *testing.T) {
	const cubot = "Mozilla/5.0 (Linux; Android 11; CUBOT NOTE 20) AppleWebKit/537.36 Chrome/118.0.0.0 Mobile Safari/537.36"
	projectID := uuid.New()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	at := hour.Add(time.Minute)
	for userAgent, count := range map[string]int{
		"ELB-HealthChecker/2.0": 4, "GPTBot/1.2 (+https://openai.com/gptbot)": 3,
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)": 2, "ExampleSpider/3.1": 1, cubot: 1,
	} {
		for range count {
			request := nginxRequest("198.51.100.7", "/", "200", "web-1")
			request["user_agent"] = userAgent
			storeLogs(t, projectID, accessLog(at, "", request))
		}
	}

	for _, excludeBots := range []bool{true, false} {
		result := scanHour(t, projectID, hour, scanOptions{ipMode: ipModeTruncate, excludeBots: excludeBots})
		result.finish(nil, excludeBots)

		totals := totalsFor(t, result, "service\n\nnginx\nweb-1")
		assert.Equal(t, int64(10), totals.bots, "every one but the phone")
		if excludeBots {
			assert.Equal(t, int64(1), totals.visitors.Estimate())
		}
		hits := map[string]int64{}
		for name, agg := range keysFor(result, "service\n\nnginx\nweb-1")[dimCrawler] {
			hits[name] = agg.hits
		}
		assert.Len(t, hits, 4)
		assert.Equal(t, int64(3), hits["GPTBot"])
		assert.Equal(t, int64(2), hits["Googlebot"])
		assert.Equal(t, int64(1), hits["ExampleSpider"], "an unknown one by its product name")
	}
}

// The hints on the page and the generated collectors: how nginx and Apache
// log how long a request took.
func Test_Scan_RequestTimesAsThePageSaysToLogThem_AreRead(t *testing.T) {
	const line = `198.51.100.7 - - [18/Nov/2026:10:14:14 +0000] "GET / HTTP/1.1" 200 512 "-" "Mozilla/5.0"`
	projectID := uuid.New()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	generated := func(host string, fields map[string]any) map[string]any {
		for name, value := range map[string]any{"service_name": "web", "host_name": host, "remote_addr": "198.51.100.7",
			"method": "GET", "path": "/", "status": "200", "referer": "-", "user_agent": "Mozilla/5.0"} {
			fields[name] = value
		}
		return fields
	}
	text := func(host string) map[string]any { return map[string]any{"service_name": "web", "host_name": host} }
	cases := []struct {
		host, message string
		fields        map[string]any
		// alias is what the duration is read from, "" for no duration.
		alias string
	}{
		{"length-and-time", line + " 733 0.250", text("length-and-time"), "access-log line"},
		{"time", line + " 0.250", text("time"), "access-log line"},
		{"forwarded", line + ` "-" 0.250`, text("forwarded"), "access-log line"},
		// Could be the request length as well as microseconds.
		{"whole-number", line + " 250000", text("whole-number"), ""},
		{"nginx", line + " 0.250", generated("nginx", map[string]any{"request_time": "0.250"}), "request_time"},
		{"apache", line + " 250000", generated("apache", map[string]any{"request_time_us": "250000"}), "request_time_us"},
		// The optional part of the pattern without a match.
		{"not-logged", line, generated("not-logged", map[string]any{"request_time_us": ""}), ""},
	}
	for i, c := range cases {
		storeLogs(t, projectID, accessLog(hour.Add(time.Duration(i+1)*time.Minute), c.message, c.fields))
	}
	result := scanHour(t, projectID, hour, scanOptions{ipMode: ipModeHash, salt: "salt"})
	for _, c := range cases {
		totals := totalsFor(t, result, "service\n\nweb\n"+c.host)
		assert.Equal(t, c.alias, decodeFormat(totals.format).Fields[fieldDuration], c.host)
		var timed int64
		for _, count := range totals.hist {
			timed += int64(count)
		}
		if c.alias == "" {
			assert.Zero(t, timed, c.host)
			continue
		}
		assert.EqualValues(t, 1, timed, c.host)
		assert.InDelta(t, 250, *totalsDTO(totals, nil, nil, nil).P95Ms, 50, c.host)
	}
}

func Test_TotalsMerge_KeepsEveryNameAFieldWasReadFrom(t *testing.T) {
	format := func(requests int64, status string, others map[string][]string) *totalsAgg {
		agg := newTotals()
		agg.requests, agg.formatWeight = requests, requests
		agg.format = fieldMap{Dialect: "combined", Fields: map[string]string{fieldStatus: status}, Others: others}.encode()
		return agg
	}
	merged := newTotals()
	merged.merge(format(1, "sc_status", nil))
	merged.merge(format(5, "status", map[string][]string{"forwarded": {"x_forwarded_for"}}))
	merged.merge(format(2, "status", nil))

	stored := decodeFormat(merged.formatText())
	assert.Equal(t, "status", stored.Fields[fieldStatus], "that of most requests")
	assert.Equal(t, map[string][]string{fieldStatus: {"status", "sc_status"}, "forwarded": {"x_forwarded_for"}},
		stored.used())

	// Merged again from what was stored, as a day is from its hours.
	day := newTotals()
	for range 2 {
		hour := newTotals()
		hour.format, hour.formatWeight = merged.formatText(), 8
		day.merge(hour)
	}
	assert.Equal(t, merged.formatText(), day.formatText())
}

func Test_Scan_OfCaddyJSON_ReadsTheResponseSize(t *testing.T) {
	projectID := uuid.New()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	storeLogs(t, projectID, accessLog(hour.Add(time.Minute),
		`{"request":{"remote_ip":"198.51.100.7","method":"GET","uri":"/cart","host":"shop.example.com"},`+
			`"bytes_read":0,"size":512,"status":200,"duration":0.250}`,
		map[string]any{"service_name": "caddy", "host_name": "web-1"}))

	result := scanHour(t, projectID, hour, scanOptions{ipMode: ipModeTruncate})

	assert.Equal(t, int64(512), totalsFor(t, result, "service\n\ncaddy\nweb-1").bytes)
}

func Test_Scan_OfJSONWithoutAReferrer_CountsItAsDirectWhereTheServerLogsReferrers(t *testing.T) {
	const from, ua = "https://news.example.com/a", `"user_agent":"Mozilla/5.0"`
	caddy := func(headers string) string {
		return `{"request":{"remote_ip":"198.51.100.7","method":"GET","uri":"/","headers":` + headers + `},"status":200}`
	}
	pino := func(headers string) string {
		return `{"req":{"method":"GET","url":"/","headers":` + headers + `},"res":{"statusCode":200}}`
	}
	flat := func(rest string) string { return `{"method":"GET","path":"/","status":200` + rest + `}` }
	traefik := func(rest string) string {
		return `{"RequestMethod":"GET","RequestPath":"/","DownstreamStatus":200` + rest + `}`
	}
	cases := []struct {
		name     string
		messages []string
		fields   []map[string]any
		direct   int64
		site     int64
	}{
		{name: "caddy", messages: []string{caddy(`{"Referer":["` + from + `"],"User-Agent":["Mozilla/5.0"]}`),
			caddy(`{"User-Agent":["Mozilla/5.0"]}`), caddy(`{}`), caddy(`{"Referer":[""]}`)}, direct: 3, site: 1},
		{name: "caddy, all direct", messages: []string{caddy(`{"User-Agent":["Mozilla/5.0"]}`)}, direct: 1},
		{name: "caddy without its headers", messages: []string{
			`{"request":{"remote_ip":"198.51.100.7","method":"GET","uri":"/"},"status":200}`}},
		{name: "caddy, an unreadable referrer", messages: []string{caddy(`{"Referer":["REDACTED"]}`)}},
		{name: "pino", messages: []string{pino(`{"referer":"` + from + `","user-agent":"Mozilla/5.0"}`),
			pino(`{"user-agent":"Mozilla/5.0"}`)}, direct: 1, site: 1},
		{name: "pino that logs chosen headers", messages: []string{pino(`{"user-agent":"Mozilla/5.0"}`)}},
		{name: "envoy json", messages: []string{`{"method":"GET","path":"/","response_code":200,"referer":null}`,
			`{"method":"GET","path":"/","response_code":200,"referer": null}`}, direct: 2},
		{name: "nginx json", messages: []string{flat(`,"http_referer":""`), flat(`,"http_referer":"` + from + `"`)},
			direct: 1, site: 1},
		{name: "traefik", messages: []string{traefik(`,"request_Referer":"` + from + `","request_User-Agent":"Mozilla/5.0"`),
			traefik(`,"request_User-Agent":"Mozilla/5.0"`)}, direct: 1, site: 1},
		{name: "traefik without the header", messages: []string{traefik(`,"request_User-Agent":"Mozilla/5.0"`)}},
		{name: "no referrer in the format", messages: []string{flat("," + ua), flat(`,"msg":"\"referer\":null"`)}},
		{name: "fields of two formats", fields: []map[string]any{
			{"method": "GET", "path": "/", "status": "200", "referer": from, "user_agent": "Mozilla/5.0"},
			{"method": "GET", "path": "/", "status": "200", "referer": "", "user_agent": "Mozilla/5.0"},
			// The common format, as the collector's pattern leaves it.
			{"method": "GET", "path": "/", "status": "200", "referer": "", "user_agent": ""}}, direct: 1, site: 1},
	}
	projectID := uuid.New()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	for i, c := range cases {
		for _, message := range c.messages {
			c.fields = append(c.fields, map[string]any{"message": message})
		}
		for _, fields := range c.fields {
			message, _ := fields["message"].(string)
			delete(fields, "message")
			fields["service_name"], fields["host_name"] = fmt.Sprintf("format-%d", i), "web-1"
			storeLogs(t, projectID, accessLog(hour.Add(time.Minute), message, fields))
		}
	}

	result := scanHour(t, projectID, hour, scanOptions{ipMode: ipModeTruncate})

	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hits := map[string]int64{}
			for sh, set := range result.keys {
				if sh.src == fmt.Sprintf("service\n\nformat-%d\nweb-1", i) {
					for site, agg := range set[dimReferrer] {
						hits[site] += agg.hits
					}
				}
			}
			assert.Equal(t, c.direct, hits[directReferrer], "direct")
			assert.Equal(t, c.site, hits["news.example.com"], "from the site")
		})
	}
}

package webanalytics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clicksFile is shared with the frontend's logsQuery.test.ts: the reports
// this test builds from logs, and for each the searches the page's clicks
// open. After a change of either side, write both parts again with
//
//	UPDATE_LOGS_CLICKS=1 go test ./internal/features/webanalytics -run LogsClicks
//	UPDATE_LOGS_CLICKS=1 npx vitest run src/features/webAnalytics/lib/logsQuery.test.ts
//
// and run this test once more.
const clicksFile = "logs_clicks.json"

type clicksScenario struct {
	Name   string       `json:"name"`
	Host   string       `json:"host"`
	Report clicksReport `json:"report"`
	Clicks []logsClick  `json:"clicks"`
}

// clicksReport is the part of a report the searches are made from.
type clicksReport struct {
	Sources     []clicksSource         `json:"sources"`
	Selected    []string               `json:"selected"`
	Hosts       []HostDTO              `json:"hosts"`
	Requests    int64                  `json:"requests"`
	Failed      int64                  `json:"failed"`
	Panels      map[string][]clicksRow `json:"panels"`
	IPMode      string                 `json:"ipMode"`
	ExcludeBots bool                   `json:"excludeBots"`
}

type clicksSource struct {
	Key          string              `json:"key"`
	IdentifiedBy string              `json:"identifiedBy"`
	Identity     []AttributeDTO      `json:"identity"`
	AllFields    map[string][]string `json:"allFields"`
	Merged       []MergedSourceDTO   `json:"merged"`
}

type clicksRow struct {
	Key  string `json:"key"`
	Hits int64  `json:"hits"`
}

// logsClick is one click: the search it opens ("" when the row can't be
// clicked) and how many requests the page showed for it.
type logsClick struct {
	Name  string   `json:"name"`
	Hits  int64    `json:"hits"`
	Query string   `json:"query"`
	Notes []string `json:"notes"`
}

// request is one request, written in the format of each scenario's server.
type request struct {
	client, method, path, status, proto, referer, ua string
	// host is the virtual host, forwarded the X-Forwarded-For header.
	host, forwarded, tls string
}

const (
	iphoneUA  = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) "
	windowsUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
	chromeOn  = windowsUA + "AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 "
	androidUA = "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) "
)

// clickRequests has what makes panel keys differ from what the logs hold.
func clickRequests() []request {
	requests := []request{
		{path: "/"}, {path: "/?utm=1"}, {path: "/search"}, {path: "/search?q=a"}, {path: "/search/?q=b"},
		{path: "/search/"}, {path: "/search", status: "404"}, {path: "/search", method: "POST"},
		{path: "/search", status: "301"}, {path: "/search", status: "304"}, {path: "/search", status: "500"},
		{path: "/shop"}, {path: "/shop/"}, {path: "/shop/search?q=c"}, {path: "/searches"}, {path: "/shop;jsessionid=1"},
		{path: "/orders/17"}, {path: "/orders/18?tab=1"}, {path: "/orders/17/items"}, {path: "/orders/18/items/"},
		{path: "/orders/new"}, {path: "/orders/"}, {path: "/orders/17/items/9"},
		{path: "/flaky"}, {path: "/flaky", status: "404"}, {path: "/flaky", status: "503"},
		{path: "/missing", status: "404", method: "HEAD"}, {path: "/missing/", status: "404"},
		{path: "/logo.svg?v=2"}, {path: "/logo.svg"}, {path: "/gone.css", status: "404"},
		{path: "/api/pay", method: "POST", status: "201"}, {path: "/api/pay", method: "DELETE", status: "403"},
		{path: "/old", proto: "HTTP/1.0"}, {path: "/fast", proto: "HTTP/2.0"}, {path: "/fast", proto: "HTTP/2.0", status: "502"},
		{client: "198.51.1.7"}, {client: "198.51.10.7"}, {client: "198.51.10.8"}, {client: "198.51.100.8"},
		// The end of another address: 0.0.2. is in 10.0.2.7 too.
		{client: "0.0.2.7"}, {client: "10.0.2.7"},
		{client: "2001:db8::1"}, {client: "2001:db8:0:5::1"}, {client: "2001:db8:85a3::7"}, {client: "2001:db8:85a3:1::7"},
		{client: "::1"},
		{referer: "https://news.example.com/a?b=c"}, {referer: "https://news.example.com"},
		{referer: "http://news.example.com:8080/"}, {referer: "https://more.news.example.com/"},
		{referer: "https://shop.example.com/cart"}, {host: "shop.example.com", referer: "https://shop.example.com/cart"},
		{host: "blog.example.com", referer: "https://shop.example.com/cart"}, {host: "blog.example.com"},
		{host: "blog.example.com", status: "404", path: "/search"},
		{tls: "TLSv1.2"},
		// Characters that mean something in a search, a pattern or JSON.
		{path: "/a_b"}, {path: "/axb"}, {path: "/x*y"}, {path: "/xzy"}, {path: "/50%25"}, {path: "/50/25"},
		{path: "/o'neil"}, {path: `/back\slash`}, {path: "/a,b(c)"}, {path: "/k:v=w"}, {path: "/AND"},
		{path: "/caf\u00e9"}, {path: "/Search"},
	}
	for _, ua := range []string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Safari/605.1.15",
		iphoneUA + "Version/17.0 Mobile/15E148 Safari/604.1", iphoneUA + "CriOS/126.0 Mobile/15E148 Safari/604.1",
		iphoneUA + "FxiOS/127.0 Mobile/15E148 Safari/605.1.15", iphoneUA + "EdgiOS/126.0 Version/17.0 Mobile/15E148 Safari/604.1",
		"Mozilla/5.0 (X11; Linux x86_64; rv:127.0) Gecko/20100101 Firefox/127.0", chromeOn + "Safari/537.36",
		chromeOn + "Safari/537.36 Edg/126.0.0.0", chromeOn + "Safari/537.36 OPR/112.0.0.0",
		chromeOn + "Safari/537.36 Vivaldi/6.8", "Mozilla/5.0 (Windows NT 10.0; WOW64; Trident/7.0; rv:11.0) like Gecko",
		androidUA + "SamsungBrowser/25.0 Chrome/121.0.0.0 Mobile Safari/537.36",
		androidUA + "Chrome/126.0.0.0 YaBrowser/24.6 Mobile Safari/537.36",
		"ExampleApp/4.2", "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		androidUA + "Chrome/126.0.0.0 Mobile Safari/537.36 (compatible; Googlebot/2.1)", "curl/8.4.0", "curl/8.4.0", "-",
		"ExampleBot/1.0 (+https://example.com)",
	} {
		requests = append(requests, request{ua: ua})
	}
	for i := range requests {
		r := &requests[i]
		r.client, r.method = firstNonEmpty(r.client, "198.51.100.7"), firstNonEmpty(r.method, "GET")
		r.path, r.status = firstNonEmpty(r.path, "/home"), firstNonEmpty(r.status, "200")
		r.proto, r.referer = firstNonEmpty(r.proto, "HTTP/1.1"), firstNonEmpty(r.referer, "-")
		r.ua, r.host = firstNonEmpty(r.ua, chromeUA), firstNonEmpty(r.host, "shop.example.com")
		r.tls = firstNonEmpty(r.tls, "TLSv1.3")
	}
	return requests
}

// clickNoise are logs that hold what the clicks look for, but aren't requests.
func clickNoise() []*logs_core.LogItem {
	noise := func(message string, fields map[string]any) *logs_core.LogItem {
		fields["service_name"], fields["host_name"] = "worker", "app-1"
		return accessLog(time.Time{}, message, fields)
	}
	return []*logs_core.LogItem{
		noise("job done", map[string]any{"status": "404"}),
		noise("job done", map[string]any{"status": "ok"}),
		noise("rendered", map[string]any{"path": "/search", "user_agent": chromeUA, "remote_addr": "198.51.10.7"}),
		noise("blocked 198.51.10.7 for Firefox/127.0 at /search now", map[string]any{}),
		noise(`{"level":"info","msg":"cache","path":"/search","user_agent":"Edg/126"}`, map[string]any{}),
	}
}

func clickLine(r request, tail string) string {
	return fmt.Sprintf(`%s - - [18/Nov/2026:10:00:00 +0000] "%s %s %s" %s 512 "%s" "%s"%s`, r.client, r.method, r.path,
		r.proto, r.status, r.referer, r.ua, tail)
}

func clickJSON(t *testing.T, r request, indent bool, status any) string {
	t.Helper()
	return encodeJSON(t, map[string]any{"level": "info", "remote_addr": r.client, "method": r.method, "path": r.path,
		"protocol": r.proto, "status": status, "referer": r.referer, "user_agent": r.ua, "host": r.host,
		"tls_version": r.tls}, indent)
}

func encodeJSON(t *testing.T, fields map[string]any, indent bool) string {
	t.Helper()
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if indent {
		encoder.SetIndent("", "  ")
	}
	require.NoError(t, encoder.Encode(fields))
	return strings.TrimSpace(buffer.String())
}

// Every click of the page opens the requests its number counted: the real
// search over the stored logs finds as many as the panel's row says.
func Test_LogsClicks_OpenExactlyTheRequestsTheReportCounted(t *testing.T) {
	path := filepath.Join("testdata", clicksFile)
	update := os.Getenv("UPDATE_LOGS_CLICKS") != ""
	var stored []clicksScenario
	if data, err := os.ReadFile(path); err == nil {
		require.NoError(t, json.Unmarshal(data, &stored))
	}
	service := func(name, host string) map[string]any { return map[string]any{"service_name": name, "host_name": host} }
	with := func(fields map[string]any, extra map[string]any) map[string]any {
		for name, value := range extra {
			fields[name] = value
		}
		return fields
	}
	nginxFields := func(r request) map[string]any {
		return map[string]any{"remote_addr": r.client, "method": r.method, "path": r.path, "protocol": r.proto,
			"status": r.status, "body_bytes_sent": "512", "referer": r.referer, "user_agent": r.ua, "host": r.host,
			"ssl_protocol": r.tls}
	}
	item := func(message string, fields map[string]any) *logs_core.LogItem {
		return accessLog(time.Time{}, message, fields)
	}
	// sent are a request's headers as servers log them that leave out a
	// Referer that wasn't sent (every other time, to have both kinds).
	sent := func(i int, r request, referer string, headers map[string]any) map[string]any {
		if r.referer == "-" && i%2 == 0 {
			delete(headers, referer)
		}
		return headers
	}
	each := func(write func(i int, r request) *logs_core.LogItem) []*logs_core.LogItem {
		items := clickNoise()
		for i, r := range clickRequests() {
			items = append(items, write(i, r))
		}
		return items
	}

	scenarios := []struct {
		name string
		logs []*logs_core.LogItem
		// settings changed before the report.
		settings UpdateSettingsDTO
		// pick are the identity keys of the sources picked, merge those merged into the first one.
		pick, merge []string
		host        string
	}{
		{name: "fields", logs: each(func(_ int, r request) *logs_core.LogItem {
			return item(clickLine(r, ""), with(service("nginx", "web-1"), nginxFields(r)))
		})},
		{name: "fields, a host picked", host: "blog.example.com", logs: each(func(_ int, r request) *logs_core.LogItem {
			return item("", with(service("nginx", "web-1"), nginxFields(r)))
		})},
		{name: "crawlers counted, OpenTelemetry names", settings: UpdateSettingsDTO{ExcludeBots: new(bool)},
			logs: each(func(_ int, r request) *logs_core.LogItem {
				return item("", with(service("edge", "web-1"), map[string]any{"client_address": r.client,
					"http_request_method": r.method, "url_path": strings.SplitN(r.path, "?", 2)[0],
					"network_protocol_version":  strings.TrimPrefix(r.proto, "HTTP/"),
					"http_response_status_code": r.status, "http_request_header_referer": r.referer,
					"user_agent_original": r.ua, "server_address": r.host, "tls_protocol_version": strings.TrimPrefix(r.tls, "TLSv")}))
			})},
		{name: "request in a field", logs: each(func(_ int, r request) *logs_core.LogItem {
			return item("", with(service("nginx", "web-1"), map[string]any{"remote_addr": r.client,
				"request": r.method + " " + r.path + " " + r.proto, "status": r.status, "http_referer": r.referer,
				"http_user_agent": r.ua}))
		})},
		{name: "ingress-nginx lines", logs: each(func(i int, r request) *logs_core.LogItem {
			// The request length is a 404 too.
			tail := fmt.Sprintf(` %d 0.012 [shop-web-80] [] 192.0.2.10:8080 512 0.010 %s 8f0c`, []int{404, 500, 731}[i%3], r.status)
			return item(clickLine(r, tail), map[string]any{"k8s_cluster_name": "contoso", "k8s_namespace_name": "ingress-nginx",
				"k8s_deployment_name": "ingress-nginx-controller"})
		})},
		{name: "lines with the virtual host, one picked", host: "blog.example.com",
			logs: each(func(_ int, r request) *logs_core.LogItem {
				return item(r.host+":443 "+clickLine(r, ""), service("apache", "web-1"))
			})},
		{name: "lines behind a load balancer", logs: each(func(_ int, r request) *logs_core.LogItem {
			forwarded := r.client
			r.client = "192.168.3.4"
			return item(clickLine(r, ` "`+forwarded+`"`), service("nginx", "web-1"))
		})},
		{name: "Envoy lines", logs: each(func(_ int, r request) *logs_core.LogItem {
			return item(fmt.Sprintf(`[2026-11-18T10:00:00.000Z] "%s %s %s" %s - 0 512 12 11 "%s" "%s" "8a1c" "%s" "192.0.2.9:8080"`,
				r.method, r.path, strings.Replace(r.proto, "2.0", "2", 1), r.status, r.client, r.ua, r.host), service("envoy", "web-1"))
		})},
		{name: "JSON messages", logs: each(func(_ int, r request) *logs_core.LogItem {
			return item(clickJSON(t, r, false, json.Number(r.status)), service("api", "web-1"))
		})},
		{name: "indented JSON messages", logs: each(func(_ int, r request) *logs_core.LogItem {
			return item(clickJSON(t, r, true, r.status), service("api", "web-1"))
		})},
		{name: "full addresses, with ports and forwarded lists",
			settings: UpdateSettingsDTO{IPMode: new(string(ipModeFull))},
			logs: each(func(i int, r request) *logs_core.LogItem {
				fields := with(service("envoy", "web-1"), map[string]any{"method": r.method, "path": r.path,
					"protocol": r.proto, "response_code": r.status, "user_agent": r.ua, "authority": r.host + ":443"})
				switch {
				case i%3 == 0:
					fields["downstream_remote_address"], fields["x_forwarded_for"] = "192.168.3.4:4411", "192.0.2.66, "+r.client
				case strings.Contains(r.client, ":"):
					fields["downstream_remote_address"] = "[" + r.client + "]:4411"
				default:
					fields["downstream_remote_address"] = r.client + ":4411"
				}
				return item("", fields)
			})},
		{name: "one source of several, with a merged one", pick: []string{"service\n\nnginx\nweb-1"},
			merge: []string{"k8s\ncontoso\ningress-nginx\ndeployment\nedge"},
			logs: each(func(i int, r request) *logs_core.LogItem {
				switch i % 5 {
				case 0:
					return item("", with(service("nginx", "web-1"), nginxFields(r)))
				case 1:
					return item(clickLine(r, ""), map[string]any{"k8s_cluster_name": "contoso",
						"k8s_namespace_name": "ingress-nginx", "k8s_deployment_name": "edge"})
				case 2:
					return item("", with(service("nginx", "web-2"), nginxFields(r)))
				case 3:
					// Also a service on a host, but counted as the named source.
					return item("", with(with(service("nginx", "web-1"), map[string]any{"obzly_source": "fabrikam-edge"}),
						nginxFields(r)))
				default:
					return item("", with(map[string]any{"service_name": "nginx", "service_namespace": "shop",
						"host_name": "web-1"}, nginxFields(r)))
				}
			})},
		{name: "all sources but one", pick: []string{"host\nweb-1", "service\n\nnginx\nweb-1", "service\n\nnginx\n",
			"unidentified"}, logs: each(func(i int, r request) *logs_core.LogItem {
			identity := []map[string]any{{"host_name": "web-1"}, service("nginx", "web-1"), {"service_name": "nginx"}, {},
				service("nginx", "web-2")}[i%5]
			return item("", with(identity, nginxFields(r)))
		})},
		{name: "logs without an identity", pick: []string{"unidentified"}, logs: each(func(i int, r request) *logs_core.LogItem {
			if i%2 == 0 {
				return item("", nginxFields(r))
			}
			return item("", with(service("nginx", "web-2"), nginxFields(r)))
		})},
		{name: "Traefik fields", logs: each(func(i int, r request) *logs_core.LogItem {
			return item("", with(service("traefik", "web-1"), sent(i, r, "request_Referer", map[string]any{"ClientHost": r.client,
				"RequestMethod": r.method, "RequestPath": r.path, "RequestProtocol": r.proto, "DownstreamStatus": r.status,
				"request_Referer": r.referer, "request_User_Agent": r.ua, "RequestHost": r.host, "TLSVersion": r.tls[4:]})))
		})},
		{name: "nested JSON messages (Node pino)", logs: each(func(i int, r request) *logs_core.LogItem {
			return item(encodeJSON(t, map[string]any{"level": 30, "req": map[string]any{"method": r.method, "url": r.path,
				"headers":       sent(i, r, "referer", map[string]any{"host": r.host, "user-agent": r.ua, "referer": r.referer}),
				"remoteAddress": r.client}, "res": map[string]any{"statusCode": json.Number(r.status)}}, false),
				service("api", "web-1"))
		})},
		{name: "nested JSON messages (Caddy)", logs: each(func(i int, r request) *logs_core.LogItem {
			return item(encodeJSON(t, map[string]any{"level": "info", "status": json.Number(r.status), "duration": 0.25,
				"request": map[string]any{"remote_ip": r.client, "method": r.method, "uri": r.path, "proto": r.proto,
					"host": r.host, "headers": sent(i, r, "Referer", map[string]any{"User-Agent": []string{r.ua}, "Referer": []string{r.referer}})}},
				false), service("caddy", "web-1"))
		})},
		{name: "JSON messages with a request line", logs: each(func(i int, r request) *logs_core.LogItem {
			// nginx with escape=json writes "" for a header that wasn't sent.
			if r.referer == "-" && i%2 == 0 {
				r.referer = ""
			}
			return item(encodeJSON(t, map[string]any{"remote_addr": r.client, "status": r.status, "http_referer": r.referer,
				"request": r.method + " " + r.path + " " + r.proto, "http_user_agent": r.ua}, false),
				service("nginx", "web-1"))
		})},
		// Searches name every field once per format, so the longest don't fit.
		{name: "one source in three formats", logs: each(func(i int, r request) *logs_core.LogItem {
			fields := service("nginx", "web-1")
			switch i % 3 {
			case 0:
				return item("", with(fields, nginxFields(r)))
			case 1:
				return item(clickLine(r, ""), fields)
			default:
				return item("", with(fields, map[string]any{"client_address": r.client, "http_request_method": r.method,
					"url_path": r.path, "network_protocol_version": r.proto, "http_response_status_code": r.status,
					"http_request_header_referer": r.referer, "user_agent_original": r.ua, "server_address": r.host}))
			}
		})},
	}
	// Too many sources for one search: it says so and finds more.
	many := each(func(i int, r request) *logs_core.LogItem {
		return item("", with(service("nginx", fmt.Sprintf("web-%d", i%40)), nginxFields(r)))
	})
	var half []string
	for n := range 20 {
		half = append(half, fmt.Sprintf("service\n\nnginx\nweb-%d", n))
	}
	scenarios = append(scenarios, struct {
		name        string
		logs        []*logs_core.LogItem
		settings    UpdateSettingsDTO
		pick, merge []string
		host        string
	}{name: "too many sources", logs: many, pick: half})

	written := make([]clicksScenario, 0, len(scenarios))
	for _, scenario := range scenarios {
		env := newTestEnv(t)
		hour := env.now().Truncate(time.Hour).Add(-3 * time.Hour)
		for i, log := range scenario.logs {
			log.Timestamp = hour.Add(time.Duration(i+1) * time.Second)
		}
		storeLogs(t, env.project.ID, scenario.logs...)
		keys := func(identities []string) []string {
			var result []string
			for _, identity := range identities {
				result = append(result, sourceKey(identity))
			}
			return result
		}
		env.report(t, hour, hour.Add(time.Hour), "")
		for _, merged := range keys(scenario.merge) {
			scenario.settings.Sources = append(scenario.settings.Sources,
				UpdateSourceDTO{Key: merged, MergedInto: sourceKey(scenario.pick[0])})
		}
		test_utils.MakePutRequest(t, env.router, env.url("settings"), "Bearer "+env.ownerToken, scenario.settings,
			http.StatusOK)
		report := clicksReportOf(t, clicksReportFor(t, env, hour, strings.Join(keys(scenario.pick), ","), scenario.host))
		result := clicksScenario{Name: scenario.name, Host: scenario.host, Report: report}
		index := slices.IndexFunc(stored, func(s clicksScenario) bool { return s.Name == scenario.name })
		if index >= 0 {
			result.Clicks = stored[index].Clicks
		}
		written = append(written, result)
		if update {
			continue
		}

		t.Run(scenario.name, func(t *testing.T) {
			require.GreaterOrEqual(t, index, 0, "write %s again", clicksFile)
			require.Equal(t, stored[index].Report, report, "the searches are made for another report: write %s again",
				clicksFile)
			clicked := 0
			for _, click := range result.Clicks {
				if click.Query == "" {
					continue
				}
				clicked++
				query, err := logs_core.ParseSearchQuery(click.Query)
				require.NoError(t, err, click.Name)
				require.NoError(t, logs_core.CheckQueryComplexity(query), "%s: %s", click.Name, click.Query)
				from, to := hour, hour.Add(time.Hour)
				found, err := logs_core.GetLogCoreRepository().ExecuteQueryForProject(env.project.ID,
					&logs_core.LogQueryRequestDTO{Query: query, Limit: 1,
						TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}})
				require.NoError(t, err, click.Name)
				if len(click.Notes) == 0 {
					assert.Equal(t, click.Hits, found.Total, "%s: %s", click.Name, click.Query)
				} else {
					assert.GreaterOrEqual(t, found.Total, click.Hits, "%s: %s", click.Name, click.Query)
				}
			}
			assert.Greater(t, clicked, 10)
		})
	}
	if update {
		data, err := json.Marshal(written)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll("testdata", 0o755))
		require.NoError(t, os.WriteFile(path, append(data, '\n'), 0o644))
	}
}

func clicksReportFor(t *testing.T, env *testEnv, hour time.Time, sources, host string) *ReportDTO {
	t.Helper()
	query := url.Values{"from": {hour.Format(time.RFC3339)}, "to": {hour.Add(time.Hour).Format(time.RFC3339)}}
	if sources != "" {
		query.Set("sources", sources)
	}
	if host != "" {
		query.Set("host", host)
	}
	var report ReportDTO
	test_utils.MakeGetRequestAndUnmarshal(t, env.router, env.url("report")+"?"+query.Encode(), "Bearer "+env.ownerToken,
		http.StatusOK, &report)
	return &report
}

func clicksReportOf(t *testing.T, report *ReportDTO) clicksReport {
	t.Helper()
	result := clicksReport{Selected: report.Selected, Hosts: report.Hosts, Requests: report.Totals.Requests,
		Failed: report.Totals.Failed, IPMode: report.IPMode, ExcludeBots: report.ExcludeBots,
		Panels: map[string][]clicksRow{}}
	for _, source := range report.Sources {
		result.Sources = append(result.Sources, clicksSource{source.Key, source.IdentifiedBy, source.Identity,
			source.AllFields, source.Merged})
	}
	slices.SortFunc(result.Sources, func(a, b clicksSource) int { return strings.Compare(a.Key, b.Key) })
	data, err := json.Marshal(report.Panels)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &result.Panels))
	// Not clickable.
	for _, panel := range []string{"systems", "devices", "countries"} {
		delete(result.Panels, panel)
	}
	return result
}

package webanalytics

import (
	"encoding/json"
	"fmt"
	"math/bits"
	"regexp"
	"slices"
	"strings"

	"obzly/internal/util/useragent"
)

// The normalized access-log schema uses OpenTelemetry semantic convention
// names in their stored form (attrnames.Normalize: client.address is
// client_address). Generated collector configs write these names; each
// field's later aliases are what web servers and older configs wrote, read
// with COALESCE at query time (first alias wins). A log line kept as plain
// text (Kubernetes container logs) is parsed with accessLineRegex, and a
// JSON body with the same aliases.
const (
	fieldClient   = "client_address"
	fieldMethod   = "http_request_method"
	fieldPath     = "url_path"
	fieldProtocol = "network_protocol_version"
	fieldStatus   = "http_response_status_code"
	fieldBytes    = "http_response_body_size"
	fieldReferer  = "http_request_header_referer"
	fieldUA       = "user_agent_original"
	fieldHost     = "server_address"
	fieldTLS      = "tls_protocol_version"
	fieldDuration = "http_server_request_duration"
)

// Alias index offsets: a field's alias index (an *_ai column) is its
// 1-based position in the fields list, aliasFromMessage+n for the JSON
// body's n-th path, or aliasFromText for the parsed text line.
const (
	aliasFromMessage = 1000
	aliasFromText    = 2000
	aliasFromEnvoy   = 2001
)

// accessLineRegex parses Apache/Nginx common and combined lines, with the
// virtual host Apache's vhost_combined puts first, the forwarded address
// nginx's "main" format puts last, and at the end the request time in
// seconds, alone or after the request length (as ingress-nginx writes them).
// The time must have a decimal point: a whole number could be a length or
// Apache's microseconds. RE2 syntax for DuckDB.
const accessLineRegex = `^(?:(\S+):\d+ )?(\S+) \S+ \S+ \[[^\]]+\] "([A-Za-z]+) (\S+)(?: (HTTP/[0-9.]+))?" (\d{3}) (\d+|-)` +
	`(?: "([^"]*)" "([^"]*)")?(?: "([^"]*)")?(?:(?: (\d+))? (\d+\.\d+))?`

// envoyLineRegex parses Envoy's default text line and Istio's, which adds
// response details before the counts and addresses at the end.
const envoyLineRegex = `^\[[^\]]+\] "([A-Za-z]+) (\S+)(?: (HTTP/[0-9.]+))?" (\d{3}) \S+ (?:\S+ \S+ "[^"]*" )?\d+ (\d+) (\d+) ` +
	`\S+ "([^"]*)" "([^"]*)" "[^"]*" "([^"]*)" "[^"]*"(?: \S+ \S+ \S+ (\S+))?`

// requestLineRegex splits nginx's $request ("GET /a HTTP/1.1").
const requestLineRegex = `^([A-Za-z]+) (\S+)(?: (HTTP/[0-9.]+))?$`

// privateAddress matches the start of an address no visitor on the internet
// has (private, loopback, link-local, carrier NAT).
const privateAddress = `(?:10\.|127\.|192\.168\.|169\.254\.|172\.(?:1[6-9]|2[0-9]|3[01])\.|` +
	`100\.(?:6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.|::1\b|f[cd][0-9a-f]{2}:|fe[89ab][0-9a-f]:)`

// Longest stored text. A path is part of a Postgres primary key, whose rows
// must stay under 2,704 bytes: a longer one failed its whole hour.
const (
	maxPathLength = 512
	maxHostLength = 253
	maxWordLength = 32
)

// accessLineGroups name accessLineRegex's groups, in order.
var accessLineGroups = []string{
	"vhost",
	"client",
	"method",
	"path",
	"proto",
	"status",
	"bytes",
	"referer",
	"ua",
	"forwarded",
	"reqlen",
	"reqtime",
}

// envoyLineGroups name envoyLineRegex's groups, in order.
var envoyLineGroups = []string{
	"method",
	"path",
	"proto",
	"status",
	"bytes",
	"reqtime",
	"forwarded",
	"ua",
	"vhost",
	"client",
}

// requestLineParts are requestLineRegex's groups by field.
var requestLineParts = map[string]int{fieldMethod: 1, fieldPath: 2, fieldProtocol: 3}

// durationBoundsMs are the response-time histogram's upper bounds; the last
// bucket is everything slower. p95 is interpolated within a bucket.
var durationBoundsMs = []float64{
	1,
	2,
	5,
	10,
	20,
	50,
	100,
	200,
	300,
	500,
	750,
	1000,
	1500,
	2000,
	3000,
	5000,
	10000,
	30000,
}

// defaultStaticExtensions are the "Static files" setting's default.
var defaultStaticExtensions = []string{
	"css",
	"js",
	"mjs",
	"map",
	"png",
	"jpg",
	"jpeg",
	"gif",
	"svg",
	"webp",
	"avif",
	"ico",
	"woff",
	"woff2",
	"ttf",
	"eot",
	"otf",
	"mp4",
	"webm",
	"mp3",
	"pdf",
	"txt",
	"xml",
	"json",
}

var staticExtensionPattern = regexp.MustCompile(`^[a-z0-9]{1,10}$`)

// fieldAlias is one name a field was written under; scale converts a
// duration to milliseconds.
type fieldAlias struct {
	name  string
	scale float64
	// path is where a JSON body holds the value when that isn't a top-level
	// key called name.
	path []string
	// requestLine: the value is a whole request line, of which the field is
	// one part.
	requestLine bool
	// seconds: some servers write seconds under this name, others
	// milliseconds (secondsSQL tells them apart).
	seconds bool
}

// accessField is one normalized field and where to read it.
type accessField struct {
	name    string
	label   string
	aliases []fieldAlias
	// bodyAliases are read from a JSON body only: nested keys, and names
	// with characters log fields don't keep.
	bodyAliases []fieldAlias
	// textGroup is the text lines' group that holds it.
	textGroup string
}

// accessFields: the order is the fields list's order (alias indexes).
var accessFields = []accessField{
	{name: fieldClient, label: "Client IP", textGroup: "client", aliases: names(
		fieldClient, "remote_addr", "downstream_remote_address", "ClientHost", "ClientAddr", "c_ip", "remote_ip",
		"http_client_ip", "request_remote_ip"),
		bodyAliases: []fieldAlias{nested("request", "remote_ip"), nested("req", "remoteAddress")}},
	{name: fieldMethod, label: "Method", textGroup: "method", aliases: append(names(
		fieldMethod, "method", "RequestMethod", "cs_method", "request_method", "http_method", "req_method"),
		requestLineAlias),
		bodyAliases: []fieldAlias{nested("request", "method"), nested("req", "method")}},
	{name: fieldPath, label: "Path", textGroup: "path", aliases: append(names(
		fieldPath, "path", "RequestPath", "cs_uri_stem", "request_path", "request_uri", "http_target", "uri", "url",
		"http_url", "req_url"), requestLineAlias),
		bodyAliases: append(names("x-envoy-origin-path"), nested("request", "uri"), nested("req", "url"))},
	{name: fieldProtocol, label: "Protocol", textGroup: "proto", aliases: append(names(
		fieldProtocol, "protocol", "RequestProtocol", "cs_version", "http_version", "http_flavor"), requestLineAlias),
		bodyAliases: []fieldAlias{nested("request", "proto")}},
	{name: fieldStatus, label: "Status", textGroup: "status", aliases: names(
		fieldStatus, "status", "response_code", "DownstreamStatus", "sc_status", "status_code", "http_status_code",
		"http_status", "statusCode", "res_statusCode"),
		bodyAliases: []fieldAlias{nested("res", "statusCode")}},
	{name: fieldBytes, label: "Bytes", textGroup: "bytes", aliases: names(
		fieldBytes, "body_bytes_sent", "bytes_sent", "DownstreamContentSize", "sc_bytes", "response_size", "bytes"),
		bodyAliases: names("size")}, // Caddy
	{name: fieldReferer, label: "Referrer", textGroup: "referer", aliases: names(
		fieldReferer, "referer", "referrer", "request_Referer", "cs_Referer_", "http_referer"),
		bodyAliases: []fieldAlias{nested("request", "headers", "Referer", "0"), nested("req", "headers", "referer")}},
	{name: fieldUA, label: "User agent", textGroup: "ua", aliases: names(
		fieldUA, "user_agent", "request_User_Agent", "cs_user_agent", "cs_User_Agent_", "http_user_agent"),
		bodyAliases: append(names("user-agent", "request_User-Agent"),
			nested("request", "headers", "User-Agent", "0"), nested("req", "headers", "user-agent"))},
	{name: fieldHost, label: "Host", textGroup: "vhost", aliases: names(
		fieldHost, "http_request_header_host", "url_domain", "host", "authority", "RequestHost", "cs_host", "cs_Host_",
		"vhost", "server_name", "request_host"),
		bodyAliases: append(names(":authority"), nested("request", "host"), nested("req", "headers", "host"))},
	{name: fieldTLS, label: "TLS", aliases: names(
		fieldTLS, "tls_version", "ssl_protocol", "TLSVersion", "downstream_tls_version")},
	{name: fieldDuration, label: "Duration", textGroup: "reqtime", aliases: []fieldAlias{
		{name: fieldDuration, scale: 1000}, {name: "duration_ms", scale: 1},
		{name: "duration", scale: 1, seconds: true}, {name: "Duration", scale: 1e-6},
		{name: "time_taken", scale: 1, seconds: true}, {name: "request_time", scale: 1000},
		{name: "request_duration_ms", scale: 1}, {name: "responseTime", scale: 1},
		{name: "request_time_us", scale: 0.001}}},
}

// requestLineAlias is nginx JSON's "request": "$request".
var requestLineAlias = fieldAlias{name: "request", scale: 1, requestLine: true}

// forwardedField is the X-Forwarded-For header. It isn't one of accessFields:
// it only replaces a private connection address (visitorAddressSQL).
var forwardedField = accessField{name: "forwarded", textGroup: "forwarded", aliases: names(
	"x_forwarded_for", "http_x_forwarded_for", "http_request_header_x_forwarded_for", "request_X_Forwarded_For"),
	bodyAliases: names("x-forwarded-for", "X-Forwarded-For", "request_X-Forwarded-For")}

// identityAttributes: what the source identity rule reads (as the
// ingestion status does): obzly_source > k8s namespace + workload (+
// cluster) > service (+ namespace) + host > cluster > host.
var identityAttributes = []string{
	"obzly_source", "k8s_cluster_name", "k8s_namespace_name", "k8s_deployment_name", "k8s_statefulset_name",
	"k8s_daemonset_name", "k8s_cronjob_name", "k8s_job_name", "service_name", "service_namespace", "host_name",
}

// workloadKinds name identityAttributes' workloads, in match order.
var workloadKinds = []struct{ attr, kind string }{
	{"k8s_deployment_name", "deployment"},
	{"k8s_statefulset_name", "statefulset"},
	{"k8s_daemonset_name", "daemonset"},
	{"k8s_cronjob_name", "cronjob"},
	{"k8s_job_name", "job"},
}

// scanOptions are the settings a scan applies; they shape how an hour is
// summarised, so a change applies to hours built afterwards.
type scanOptions struct {
	ipMode           string
	salt             string
	excludeBots      bool
	staticExtensions []string
}

// sqlLayout is the SQL that reads each alias and identity attribute from a
// log's fields and from its JSON body.
type sqlLayout struct {
	fields, body *jsonColumns
	// fieldValues and bodyValues are each field's aliases' expressions, in
	// alias index order.
	fieldValues map[string][]string
	bodyValues  map[string][]string
	identity    map[string]string
	// caddyHeaders is the headers object of a Caddy JSON body.
	caddyHeaders string
}

// jsonColumns reads many values of a JSON document in one pass, as a struct
// (json_transform): a lookup per path cost three times as much. Struct field
// names ignore case and hold one type, so a path that clashes with an
// earlier one is looked up by itself. The struct is wide, so tableSQL turns
// it into one value per field right away: each step that kept it held a
// buffer per path and ran small sandboxes out of memory.
type jsonColumns struct {
	// column names the struct; its extra paths are column+"x", a list.
	column string
	shape  map[string]any
	extra  []string
	values map[string]string
}

// nested is a value inside a JSON body's objects ("0" is a list's first).
func nested(path ...string) fieldAlias {
	return fieldAlias{name: strings.TrimSuffix(strings.Join(path, "."), ".0"), scale: 1, path: path}
}

func names(list ...string) []fieldAlias {
	aliases := make([]fieldAlias, len(list))
	for i, name := range list {
		aliases[i] = fieldAlias{name: name, scale: 1}
	}
	return aliases
}

func newSQLLayout() *sqlLayout {
	layout := &sqlLayout{
		fields:      newJSONColumns("fv"),
		body:        &jsonColumns{column: "mv", values: map[string]string{}},
		fieldValues: map[string][]string{},
		bodyValues:  map[string][]string{},
		identity:    map[string]string{},
	}
	for _, field := range append(slices.Clone(accessFields), forwardedField) {
		for _, alias := range field.aliases {
			layout.fieldValues[field.name] = append(layout.fieldValues[field.name],
				layout.fields.value([]string{alias.name}))
		}
		for _, alias := range field.inBody() {
			path := alias.path
			if len(path) == 0 {
				path = []string{alias.name}
			}
			layout.bodyValues[field.name] = append(layout.bodyValues[field.name], layout.body.value(path))
		}
	}
	layout.caddyHeaders = layout.body.value([]string{"request", "headers"})
	for _, attribute := range identityAttributes {
		layout.identity[attribute] = layout.fields.value([]string{attribute})
	}
	return layout
}

func newJSONColumns(column string) *jsonColumns {
	return &jsonColumns{column: column, shape: map[string]any{}, values: map[string]string{}}
}

// value is the SQL of the text at path ("0" is a list's first), which it
// adds to what the document is read for.
func (c *jsonColumns) value(path []string) string {
	id := strings.Join(path, "\x00")
	if known := c.values[id]; known != "" {
		return known
	}
	inStruct := c.shape != nil && c.add(path)
	expr := c.column
	jsonPath := "$"
	for _, name := range path {
		if name == "0" {
			expr += "[1]"
			jsonPath += "[0]"
		} else {
			expr += `."` + name + `"`
			jsonPath += `."` + name + `"`
		}
	}
	if !inStruct {
		c.extra = append(c.extra, jsonPath)
		expr = fmt.Sprintf("%sx[%d]", c.column, len(c.extra))
	}
	c.values[id] = expr
	return expr
}

// add puts path in the struct's shape; false when it clashes.
func (c *jsonColumns) add(path []string) bool {
	level := c.shape
	for i, part := range path {
		for name := range level {
			if name != part && strings.EqualFold(name, part) {
				return false
			}
		}
		existing, known := level[part]
		if i == len(path)-1 {
			if known {
				return false
			}
			level[part] = "VARCHAR"
			return true
		}
		if path[i+1] == "0" {
			if known {
				return false
			}
			level[part] = []any{"VARCHAR"}
			return true
		}
		next, isObject := existing.(map[string]any)
		if known && !isObject {
			return false
		}
		if !known {
			next = map[string]any{}
			level[part] = next
		}
		level = next
	}
	return false
}

// sql reads document (a JSON expression) into the struct and extra columns.
func (c *jsonColumns) sql(document string) string {
	var columns []string
	if len(c.shape) > 0 {
		shape, _ := json.Marshal(c.shape)
		columns = append(columns, "json_transform("+document+", "+sqlString(string(shape))+") AS "+c.column)
	}
	if len(c.extra) > 0 {
		columns = append(columns, "json_extract_string("+document+", "+sqlStringList(c.extra)+") AS "+c.column+"x")
	}
	return strings.Join(columns, ", ")
}

// inBody are the names a JSON body is read by, in alias index order.
func (f accessField) inBody() []fieldAlias {
	return slices.Concat(f.aliases, f.bodyAliases)
}

// bodyKey is the key a JSON body must hold for the alias to have a value.
func (a fieldAlias) bodyKey() string {
	key := a.name
	for _, part := range a.path {
		if part != "0" {
			key = part
		}
	}
	return key
}

// aliasName names an *_ai alias index: the attribute, "message JSON: x" or
// "access-log line"; "" for none.
func aliasName(fieldName string, index int) string {
	field := fieldByName(fieldName)
	if fieldName == forwardedField.name {
		field = &forwardedField
	}
	if field == nil || index <= 0 {
		return ""
	}
	switch {
	case index == aliasFromEnvoy:
		return "Envoy log line"
	case index >= aliasFromText:
		return "access-log line"
	case index >= aliasFromMessage:
		position := index - aliasFromMessage
		if aliases := field.inBody(); position >= 1 && position <= len(aliases) {
			return "message JSON: " + aliases[position-1].name
		}
		return ""
	}
	if index <= len(field.aliases) {
		return field.aliases[index-1].name
	}
	return ""
}

// aliasBitSQL is column's alias index as one bit, for bit_or to collect
// every alias a source used: attributes from bit 0, JSON body names from
// bit 20, text lines from bit 60.
func aliasBitSQL(column string) string {
	return fmt.Sprintf(
		"1::BIGINT << (CASE WHEN %[1]s > %[2]d THEN %[1]s - %[3]d WHEN %[1]s > %[4]d THEN %[1]s - %[5]d "+
			"ELSE %[1]s - 1 END)",
		column,
		aliasFromText-1,
		aliasFromText-60,
		aliasFromMessage,
		aliasFromMessage+1-20,
	)
}

// aliasIndexes are the alias indexes in what aliasBitSQL collected, in order.
func aliasIndexes(collected uint64) []int {
	var indexes []int
	for ; collected != 0; collected &= collected - 1 {
		bit := bits.TrailingZeros64(collected)
		switch {
		case bit >= 60:
			indexes = append(indexes, aliasFromText+bit-60)
		case bit >= 20:
			indexes = append(indexes, aliasFromMessage+1+bit-20)
		default:
			indexes = append(indexes, bit+1)
		}
	}
	return indexes
}

func fieldByName(name string) *accessField {
	for i := range accessFields {
		if accessFields[i].name == name {
			return &accessFields[i]
		}
	}
	return nil
}

// sanitizeStaticExtensions keeps lowercase alphanumeric extensions (they are
// spliced into SQL), without dots, deduplicated.
func sanitizeStaticExtensions(raw string) []string {
	seen := map[string]bool{}
	var out []string
	for part := range strings.FieldsFuncSeq(strings.ToLower(raw), func(r rune) bool {
		return r == ' ' || r == ',' || r == ';' || r == '\n' || r == '\t'
	}) {
		part = strings.TrimPrefix(part, ".")
		if staticExtensionPattern.MatchString(part) && !seen[part] {
			seen[part] = true
			out = append(out, part)
		}
	}
	return out
}

// accessFilterSQL keeps the access logs among tableSQL's rows: a status and
// a method or path. It is the table's filter (ScopedSQLRequestDTO.TableFilter),
// not tableSQL's WHERE: DuckDB pushes a WHERE down through the projections.
const accessFilterSQL = "status BETWEEN 100 AND 599 AND (method IS NOT NULL OR path IS NOT NULL)"

// rawColumns are the raw columns tableSQL reads.
var rawColumns = []string{"timestamp", "message", "fields"}

// rawFilterSQL is a cheap pre-filter over the raw rows, evaluated inside the
// segment scan, that keeps every row tableSQL can count and few others, so
// an hour of host logs isn't read into the table at all. Plain string
// predicates only (no JSON functions or casts, which fail or get copied when
// pushed down). It follows tableSQL's sources:
//   - a status from the fields means a status alias key ("status") in the
//     fields JSON; from a JSON message, a message that starts with "{" and
//     holds the key; from a text line, a message with `] "` (the only lines
//     tableSQL runs accessLineRegex on), which also gives the method and path.
//   - a method or path likewise from the fields or a JSON message (the text
//     line is read only when no status came from the fields or JSON).
//
// So: text line OR (status from fields or JSON AND method/path from fields
// or JSON). A key spelt with JSON escapes (\u0073tatus) would be missed;
// the ingest and web servers don't write those.
//
// A key is looked for by its end (`status"` also finds "sc_status"), so few
// searches find them all.
func rawFilterSQL() string {
	hasKey := func(column string, keys []string) string {
		var parts []string
		for i, key := range keys {
			covered := slices.ContainsFunc(keys, func(other string) bool {
				return other != key && strings.HasSuffix(key, other)
			})
			if !covered && slices.Index(keys, key) == i {
				parts = append(parts, "contains("+column+", "+sqlString(key+`"`)+")")
			}
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	known := func(fieldNames ...string) string {
		var inFields, inBody []string
		for _, name := range fieldNames {
			field := fieldByName(name)
			for _, alias := range field.aliases {
				inFields = append(inFields, alias.name)
			}
			for _, alias := range field.inBody() {
				inBody = append(inBody, alias.bodyKey())
			}
		}
		return "(" + hasKey(
			"fields",
			inFields,
		) + " OR (starts_with(message, '{') AND " + hasKey(
			"message",
			inBody,
		) + "))"
	}
	return `(contains(message, '] "') OR (` + known(fieldStatus) + " AND " + known(fieldMethod, fieldPath) + "))"
}

// tableSQL is the trusted SELECT over "raw" that materializes the
// normalized access logs (one row per request), with its bind arguments.
// Only rows with a status and a method or path count as access logs
// (accessFilterSQL, applied to the table).
func tableSQL(opts scanOptions) (string, []any) {
	layout := newSQLLayout()

	// The JSON functions fail a whole scan on one value that isn't JSON,
	// and a CASE WHEN json_valid(...) guard didn't stop it in every plan
	// DuckDB picks (plain-text lines failed hours in production), so values
	// go through TRY_CAST, which is NULL for anything that isn't JSON.
	jsonMessage := "TRY_CAST(CASE WHEN starts_with(message, '{') THEN message END AS JSON)"
	level1 := "SELECT CAST(timestamp AS TIMESTAMP) AS ts, message, contains(fields, '\"x_edge_') AS cloudfront, " +
		layout.fields.sql("TRY_CAST(fields AS JSON)") + ", " + layout.body.sql(jsonMessage) + " FROM raw"

	allFields := append(slices.Clone(accessFields), forwardedField)
	level2 := []string{"ts", "message"}
	for _, field := range allFields {
		level2 = append(level2, jsonValueSQL(layout, field)+" AS "+field.name+"_json",
			jsonAliasSQL(layout, field)+" AS "+field.name+"_jsonai")
	}
	level2 = append(level2, emptyRefererSQL(layout)+" AS referer_empty")
	for _, attribute := range identityAttributes {
		level2 = append(level2, fmt.Sprintf("NULLIF(%s, '') AS id_%s", layout.identity[attribute], attribute))
	}
	level2SQL := "SELECT " + strings.Join(level2, ", ") + " FROM (" + level1 + ") l1"

	// The text line is read only when no status came from the JSON.
	line := func(regex string, groups []string, startsWith string) string {
		return "CASE WHEN " + fieldStatus + "_json IS NULL AND message LIKE '%] \"%' AND " + startsWith +
			" THEN regexp_extract(message, " + sqlString(regex) + ", " + sqlStringList(groups) + ") END"
	}
	level2SQL = "SELECT * EXCLUDE (message), " +
		line(accessLineRegex, accessLineGroups, "NOT starts_with(message, '[')") + " AS rx, " +
		line(envoyLineRegex, envoyLineGroups, "starts_with(message, '[')") + " AS ex FROM (" + level2SQL + ") l2a"

	level3 := []string{"ts", "referer_empty"}
	for _, field := range allFields {
		level3 = append(level3,
			"COALESCE("+strings.Join(append([]string{field.name + "_json"}, lineValues(field)...), ", ")+") AS "+
				field.name+"_raw",
			lineAliasSQL(field)+" AS "+field.name+"_ai")
	}
	for _, attribute := range identityAttributes {
		level3 = append(level3, "id_"+attribute)
	}
	level3SQL := "SELECT " + strings.Join(level3, ", ") + " FROM (" + level2SQL + ") l2"

	level4 := []string{
		"ts",
		identitySQL() + " AS src",
		fmt.Sprintf("coalesce(left(lower(regexp_replace(trim(%s_raw), ':[0-9]+$', '')), %d), '') AS host", fieldHost,
			maxHostLength),
		// The first address of a list, without a port.
		addressSQL("trim(split_part("+fieldClient+"_raw, ',', 1))") + " AS connection",
		"forwarded_raw", "forwarded_ai",
		fmt.Sprintf("left(upper(trim(%s_raw)), %d) AS method", fieldMethod, maxWordLength),
		pathSQL(fieldPath+"_raw") + " AS path",
		fmt.Sprintf("left(%s, %d) AS proto", protocolSQL(fieldProtocol+"_raw"), maxWordLength),
		"TRY_CAST(" + fieldStatus + "_raw AS INTEGER) AS status",
		"TRY_CAST(" + fieldBytes + "_raw AS BIGINT) AS bytes",
		fmt.Sprintf("left(%s, %d) AS ref_host", refererHostSQL(fieldReferer+"_raw", "referer_empty"), maxHostLength),
		"left(" + fieldUA + "_raw, 512) AS ua",
		fmt.Sprintf("left(%s, %d) AS tls", tlsSQL(fieldTLS+"_raw"), maxWordLength),
		fieldDuration + "_raw AS dur",
		"id_service_name AS id_service", "id_host_name AS id_hostname", "id_k8s_cluster_name AS id_cluster",
		"id_k8s_namespace_name AS id_namespace",
	}
	for _, field := range accessFields {
		level4 = append(level4, field.name+"_ai AS ai_"+shortName(field.name))
	}
	level4SQL := "SELECT " + strings.Join(level4, ", ") + " FROM (" + level3SQL + ") l3"
	level4SQL = "SELECT * EXCLUDE (forwarded_raw), " + publicForwardedSQL("connection", "forwarded_raw") +
		" AS forwarded FROM (" + level4SQL + ") l4a"
	level4SQL = "SELECT * EXCLUDE (connection, forwarded, forwarded_ai), coalesce(NULLIF(" + addressSQL("forwarded") +
		", ''), connection) AS client_c, CASE WHEN forwarded <> '' THEN forwarded_ai END AS ai_forwarded FROM (" +
		level4SQL + ") l4c"

	ipv4 := `regexp_matches(client_c, '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$')`
	ipv6 := `regexp_matches(client_c, '^[0-9a-f:]{2,45}$') AND contains(client_c, ':')`
	prefixSQL := "CASE WHEN " + ipv4 + ` THEN regexp_replace(client_c, '\.[0-9]+$', '.0') || '/24' ` +
		"WHEN " + ipv6 + ` THEN regexp_replace(array_to_string(list_resize(string_split(split_part(client_c, '::', 1), ':'), 3, '0'), ':'), '^:', '0:') || '::/48' END`
	ipKeySQL := prefixSQL
	var args []any
	switch opts.ipMode {
	case ipModeFull:
		ipKeySQL = "client"
	case ipModeHash:
		ipKeySQL = "CASE WHEN client IS NOT NULL THEN 'ip#' || left(sha256(? || client), 12) END"
		args = append(args, opts.salt)
	}
	staticSQL := "false"
	if len(opts.staticExtensions) > 0 {
		staticSQL = "path IS NOT NULL AND regexp_matches(lower(path), " +
			sqlString(`\.(`+strings.Join(opts.staticExtensions, "|")+`)$`) + ")"
	}
	botSQL := "ua IS NOT NULL AND (trim(ua) IN ('', '-') OR regexp_matches(ua, " +
		sqlString(useragent.BotPattern) + "))"
	excludeBots := "false"
	if opts.excludeBots {
		excludeBots = "true"
	}

	level5 := []string{
		"*",
		prefixSQL + " AS prefix",
		staticSQL + " AS is_static",
		botSQL + " AS bot",
		"CASE WHEN path IS NOT NULL AND NOT (" + staticSQL + ") THEN " + groupIDsSQL("path") + " END AS grouped",
	}
	level5SQL := "SELECT " + strings.Join(level5, ", ") + " FROM (SELECT *, CASE WHEN " + ipv4 + " OR (" + ipv6 +
		") THEN client_c END AS client FROM (" + level4SQL + ") l4) l4b"

	final := []string{
		"ts",
		"src",
		"host",
		"client",
		ipKeySQL + " AS ipkey",
		"prefix",
		"method",
		"path",
		"coalesce(NULLIF(rtrim(" + groupTokensSQL(
			"grouped",
		) + ", '/'), ''), CASE WHEN grouped IS NOT NULL THEN '/' END) AS page",
		"is_static",
		"proto",
		"status",
		"bytes",
		"ref_host",
		"ua",
		"bot",
		"CASE WHEN client IS NOT NULL AND NOT (bot AND " + excludeBots + ") THEN hash(client || '|' || coalesce(ua, '')) END AS vhash",
		"(bot AND " + excludeBots + ") AS hidden",
		"(client IS NOT NULL AND regexp_matches(client, " + sqlString("^"+privateAddress) + ")) AS private_client",
		"tls",
		"dur",
		"id_service",
		"id_hostname",
		"id_cluster",
		"id_namespace",
		"ai_forwarded",
	}
	for _, field := range accessFields {
		final = append(final, "ai_"+shortName(field.name))
	}
	return "SELECT " + strings.Join(final, ", ") + " FROM (" + level5SQL + ") l5", args
}

// jsonValueSQL is a field's value from the fields, then from a JSON body:
// the first alias found. "" and "-" count as missing except for the referrer
// and user agent, where "-" means the field is logged but empty. One CASE
// with boolean checks: a COALESCE of NULLIFs held three text buffers per
// alias and doubled the memory a scan needs.
func jsonValueSQL(layout *sqlLayout, field accessField) string {
	return eachAlias(layout, field, func(alias fieldAlias, expr string, _ int) string {
		value, known := aliasValueSQL(layout, field, alias, expr)
		return "WHEN " + known + " THEN " + value
	})
}

// eachAlias is a CASE with when's branch for each alias, in index order.
func eachAlias(
	layout *sqlLayout,
	field accessField,
	when func(alias fieldAlias, expr string, index int) string,
) string {
	var branches []string
	for i, expr := range layout.fieldValues[field.name] {
		branches = append(branches, when(field.aliases[i], expr, i+1))
	}
	inBody := field.inBody()
	for i, expr := range layout.bodyValues[field.name] {
		branches = append(branches, when(inBody[i], expr, aliasFromMessage+i+1))
	}
	return "CASE " + strings.Join(branches, " ") + " END"
}

// lineValues are a field's values from a parsed text line.
func lineValues(field accessField) []string {
	var parts []string
	for _, line := range textLines(field) {
		value := "NULLIF(" + line.column + "." + field.textGroup + ", '')"
		switch field.name {
		case fieldDuration:
			value = fmt.Sprintf("TRY_CAST(%s AS DOUBLE) * %g", value, line.scale)
		case fieldStatus:
			value = "TRY_CAST(" + value + " AS INTEGER)"
		case forwardedField.name, fieldHost:
			value = "NULLIF(" + value + ", '-')"
		}
		parts = append(parts, value)
	}
	return parts
}

// textLine is a parsed text line that logs a field.
type textLine struct {
	column string
	alias  int
	// scale converts its duration to milliseconds: ingress-nginx's
	// $request_time is seconds, Envoy's duration is milliseconds.
	scale float64
}

func textLines(field accessField) []textLine {
	var lines []textLine
	if slices.Contains(accessLineGroups, field.textGroup) {
		lines = append(lines, textLine{"rx", aliasFromText, 1000})
	}
	if slices.Contains(envoyLineGroups, field.textGroup) {
		lines = append(lines, textLine{"ex", aliasFromEnvoy, 1})
	}
	return lines
}

// aliasValueSQL is what the field has when expr holds alias's text, and
// whether it has anything.
func aliasValueSQL(layout *sqlLayout, field accessField, alias fieldAlias, expr string) (value, known string) {
	switch {
	case alias.requestLine:
		return fmt.Sprintf("NULLIF(regexp_extract(%s, %s, %d), '')", expr, sqlString(requestLineRegex),
			requestLineParts[field.name]), "regexp_matches(" + expr + ", " + sqlString(requestLineRegex) + ")"
	case field.name == fieldReferer || field.name == fieldUA:
		return expr, expr + " <> ''"
	case field.name == fieldStatus:
		// The first status that is a number: "status": "ok" next to
		// "status_code": 200 is no status.
		value = "TRY_CAST(" + expr + " AS INTEGER)"
		return value, value + " IS NOT NULL"
	case field.name == fieldDuration:
		scale := fmt.Sprintf("%g", alias.scale)
		if alias.seconds {
			scale = "CASE WHEN " + secondsSQL(layout, alias, expr) + " THEN 1000 ELSE " + scale + " END"
		}
		value = "TRY_CAST(" + expr + " AS DOUBLE)"
		return value + " * " + scale, value + " IS NOT NULL"
	}
	return expr, expr + " NOT IN ('', '-')"
}

// secondsSQL tells a duration in seconds from one in milliseconds.
// time_taken: CloudFront's is seconds, with a fraction; IIS's is whole
// milliseconds. duration: Caddy's is seconds (told by its request_remote_ip,
// or a request_uri and a fraction).
func secondsSQL(layout *sqlLayout, alias fieldAlias, value string) string {
	fraction := "contains(" + value + ", '.')"
	if alias.name == "time_taken" {
		return "cloudfront OR " + fraction
	}
	present := func(fieldName string, names ...string) string {
		field := fieldByName(fieldName)
		var parts []string
		for i, candidate := range field.aliases {
			if slices.Contains(names, candidate.name) {
				parts = append(parts, layout.fieldValues[fieldName][i]+" IS NOT NULL")
			}
		}
		for i, candidate := range field.inBody() {
			if slices.Contains(names, candidate.name) {
				parts = append(parts, layout.bodyValues[fieldName][i]+" IS NOT NULL")
			}
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	return present(fieldClient, "request_remote_ip", "request.remote_ip") + " OR (" +
		present(fieldPath, "request_uri", "request.uri") + " AND " + fraction + ")"
}

// jsonAliasSQL is which alias jsonValueSQL used (see aliasName). A "-" counts
// here: it shows which name the format logs the field under.
func jsonAliasSQL(layout *sqlLayout, field accessField) string {
	return "CAST(" + eachAlias(layout, field, func(alias fieldAlias, expr string, index int) string {
		known := expr + " <> ''"
		if alias.requestLine || field.name == fieldStatus {
			_, known = aliasValueSQL(layout, field, alias, expr)
		}
		return fmt.Sprintf("WHEN %s THEN %d", known, index)
	}) + " AS SMALLINT)"
}

// lineAliasSQL adds the text lines to jsonAliasSQL's index.
func lineAliasSQL(field accessField) string {
	index := field.name + "_jsonai"
	for _, line := range textLines(field) {
		index += fmt.Sprintf(", CASE WHEN NULLIF(%s.%s, '') IS NOT NULL THEN %d END", line.column, field.textGroup,
			line.alias)
	}
	return "CAST(COALESCE(" + index + ") AS SMALLINT)"
}

// addressSQL is an address in lower case without a port or brackets.
func addressSQL(expr string) string {
	return "lower(CASE " +
		"WHEN regexp_matches(" + expr + `, '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+:[0-9]+$') THEN split_part(` + expr + ", ':', 1) " +
		"WHEN regexp_matches(" + expr + `, '^\[.*\](:[0-9]+)?$') THEN regexp_extract(` + expr + `, '^\[(.*)\]', 1) ` +
		"WHEN regexp_matches(" + expr + `, '(?i)^::ffff:[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$') THEN substr(` + expr + ", 8) " +
		"ELSE " + expr + " END)"
}

// publicForwardedSQL is the visitor's address behind a load balancer: with a
// private connection address, the last public one in the forwarded list,
// which is the one the nearest proxy added. Anyone can send the header, so
// it never replaces a public connection address.
func publicForwardedSQL(connection, forwarded string) string {
	const address = `\[[0-9a-f:.]+\](?::[0-9]+)?|(?:::ffff:)?[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+(?::[0-9]+)?|[0-9a-f]*:[0-9a-f:]+`
	public := "regexp_replace(',' || left(" + forwarded + ", 1024), " +
		sqlString(`(?i),\s*\[?(?:::ffff:)?`+privateAddress+`[^,]*`) + ", '', 'g')"
	return "CASE WHEN " + forwarded + " IS NOT NULL AND regexp_matches(" + connection + ", " +
		sqlString("^"+privateAddress) + ") THEN regexp_extract(" + public + ", " +
		sqlString(`(?i).*,\s*(`+address+`)\s*(?:,|$)`) + ", 1) END"
}

// pathSQL is a request's path alone: without the scheme and host of an
// absolute URL, the query (also an escaped one) and ;jsessionid=, cut to
// maxPathLength.
func pathSQL(expr string) string {
	path := "CASE WHEN regexp_matches(" + expr + ", '^[a-zA-Z][a-zA-Z0-9+.-]*://') THEN '/' || ltrim(regexp_extract(" +
		expr + ", '^[^:]+://[^/?#]*(/[^?#]*)', 1), '/') ELSE " + expr + " END"
	for _, end := range []string{"?", ";", "%3F", "%3f"} {
		path = "split_part(" + path + ", " + sqlString(end) + ", 1)"
	}
	return fmt.Sprintf("NULLIF(left(%s, %d), '')", path, maxPathLength)
}

// identitySQL builds the identity key the ingestion status uses
// ("source\n<name>", "k8s\n<cluster>\n<namespace>\n<kind>\n<name>", ...).
func identitySQL() string {
	nl := " || chr(10) || "
	var workloadCase []string
	var workloadNames []string
	for _, workload := range workloadKinds {
		workloadCase = append(workloadCase, "WHEN id_"+workload.attr+" IS NOT NULL THEN '"+workload.kind+"'")
		workloadNames = append(workloadNames, "id_"+workload.attr)
	}
	workloadName := "COALESCE(" + strings.Join(workloadNames, ", ") + ")"
	return "CASE WHEN id_obzly_source IS NOT NULL THEN 'source'" + nl + "id_obzly_source " +
		"WHEN id_k8s_namespace_name IS NOT NULL AND " + workloadName + " IS NOT NULL THEN 'k8s'" + nl +
		"coalesce(id_k8s_cluster_name, '')" + nl + "id_k8s_namespace_name" + nl +
		"CASE " + strings.Join(workloadCase, " ") + " END" + nl + workloadName + " " +
		"WHEN id_service_name IS NOT NULL THEN 'service'" + nl + "coalesce(id_service_namespace, '')" + nl +
		"id_service_name" + nl + "coalesce(id_host_name, '') " +
		"WHEN id_k8s_cluster_name IS NOT NULL THEN 'cluster'" + nl + "id_k8s_cluster_name " +
		"WHEN id_host_name IS NOT NULL THEN 'host'" + nl + "id_host_name " +
		"ELSE 'unidentified' END"
}

// protocolSQL turns "1.1", "HTTP/1.1" and "HTTP/2.0" into "HTTP/1.1", "HTTP/2".
func protocolSQL(expr string) string {
	upper := "upper(trim(" + expr + "))"
	return "regexp_replace(CASE WHEN regexp_matches(" + upper + ", '^[0-9.]+$') THEN 'HTTP/' || " + upper +
		" ELSE " + upper + ` END, '^HTTP/([23])\.0$', 'HTTP/\1')`
}

// tlsSQL turns "1.3", "TLSv1.3" and "TLS 1.3" into "TLSv1.3".
func tlsSQL(expr string) string {
	trimmed := "trim(" + expr + ")"
	return "CASE WHEN regexp_matches(" + trimmed + ", '^[0-9.]+$') THEN 'TLSv' || " + trimmed +
		" ELSE regexp_replace(" + trimmed + ", '(?i)^tls ?v?', 'TLSv') END"
}

// refererHostSQL is the referrer's host: NULL when the format doesn't log a
// referrer, "(direct or none)" when it's empty or, with none, empty says that
// the format has one.
func refererHostSQL(expr, empty string) string {
	host := "lower(regexp_extract(" + expr + ", '^[a-zA-Z][a-zA-Z0-9+.-]*://([^/:?#]+)', 1))"
	return "CASE WHEN " + expr + " IS NULL THEN CASE WHEN " + empty + " THEN '" + directReferrer + "' END WHEN trim(" +
		expr + ") IN ('', '-') THEN '" + directReferrer + "' ELSE NULLIF(" + host + ", '') END"
}

// emptyRefererSQL: a JSON body that shows the server logs the referrer but got
// none: Caddy writes every header it got, so one it leaves out wasn't sent;
// Envoy writes null and nginx (escape=json) "". A field that is "" says
// nothing: a collector's pattern leaves that for lines without a referrer.
func emptyRefererSQL(layout *sqlLayout) string {
	var keys []string
	for _, alias := range fieldByName(fieldReferer).inBody() {
		if key := regexp.QuoteMeta(alias.bodyKey()); !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return "coalesce(" + layout.caddyHeaders + ` IS NOT NULL OR (starts_with(message, '{') AND ` +
		"regexp_matches(message, " + sqlString(`"(?:`+strings.Join(keys, "|")+`)"\s*:\s*(?:null|"")`) + ")), false)"
}

// groupIDsSQL groups the parts of paths that differ per item or person as
// :id, as log patterns do, so /catalog/42 and /catalog/43 count together:
// numbers, UUIDs, long hex, ULIDs, e-mail addresses and JWTs. It leaves a
// "/" at the end.
func groupIDsSQL(expr string) string {
	value := expr + " || '/'"
	for _, pattern := range []string{
		`/[0-9]+/`,
		`/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}/`,
		`/[0-9a-fA-F]{16,}/`,
		`/[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}/`,
		`/[^/@]+(?:@|%40)[^/]+/`,
		`/eyJ[^/.]*\.[^/.]*\.[^/]*/`,
	} {
		// Twice: adjacent IDs share the slash between them.
		for range 2 {
			value = "regexp_replace(" + value + ", " + sqlString(pattern) + ", '/:id/', 'g')"
		}
	}
	// Every one of them has a digit or an "@".
	return "CASE WHEN regexp_matches(" + expr + ", '[0-9@]') THEN " + value + " ELSE " + expr + " END"
}

// groupTokensSQL groups the tokens left: 20 or more characters without a
// hyphen that mix digits, upper and lower case. Words joined by hyphens
// (article names) stay.
func groupTokensSQL(expr string) string {
	token := "len(list_filter(string_split(part, '-'), run -> length(run) >= 20 AND regexp_matches(run, '[0-9]') " +
		"AND regexp_matches(run, '[A-Z]') AND regexp_matches(run, '[a-z]'))) > 0"
	return "CASE WHEN regexp_matches(" + expr + ", '[^/-]{20}') THEN array_to_string(list_transform(string_split(" +
		expr + ", '/'), part -> CASE WHEN " + token + " THEN ':id' ELSE part END), '/') ELSE " + expr + " END"
}

func shortName(field string) string {
	switch field {
	case fieldClient:
		return "client"
	case fieldMethod:
		return "method"
	case fieldPath:
		return "path"
	case fieldProtocol:
		return "proto"
	case fieldStatus:
		return "status"
	case fieldBytes:
		return "bytes"
	case fieldReferer:
		return "referer"
	case fieldUA:
		return "ua"
	case fieldHost:
		return "host"
	case fieldTLS:
		return "tls"
	case forwardedField.name:
		return forwardedField.name
	default:
		return "dur"
	}
}

func sqlString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func sqlStringList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = sqlString(value)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

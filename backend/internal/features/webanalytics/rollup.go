package webanalytics

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"obzly/internal/util/geoip"
	"obzly/internal/util/sketch"
	"obzly/internal/util/useragent"
)

// Dimensions of the top lists. dimUA and dimPrefix exist only inside a scan:
// they become browsers/systems/devices and countries before anything is
// stored, so neither User-Agents nor address prefixes are kept.
const (
	dimPage     = 1
	dimStatic   = 2
	dimNotFound = 3
	dimReferrer = 4
	dimIP       = 5
	dimMethod   = 6
	dimProtocol = 7
	dimTLS      = 8
	dimStatus   = 9
	dimBrowser  = 10
	dimOS       = 11
	dimDevice   = 12
	dimCountry  = 13
	dimCrawler  = 14

	dimUA     = 100
	dimPrefix = 101
)

// Presence counters (totalsAgg.with): how many requests logged each field,
// which tells which formats lack referrers, durations or TLS.
const (
	withClient = iota
	withBytes
	withReferer
	withUA
	withDuration
	withTLS
	withHost
	withProtocol
	withCount
)

const (
	// maxHostsPerSource: hosts kept apart per source and window; the rest
	// count as otherHost (scanners send any Host header).
	maxHostsPerSource = 10
	// maxKeyBytes and maxHostBytes keep a stored row's primary key under the
	// 2,704 bytes a Postgres index row may have.
	maxKeyBytes  = 2000
	maxHostBytes = 400
	// storedDayKeys: rows kept per list in a day's rollup.
	storedDayKeys = 200
)

// keyLimits are rows kept per list per source, host and hour.
var keyLimits = map[int]int{
	dimPage: 100, dimStatic: 100, dimNotFound: 100, dimReferrer: 100, dimIP: 100,
	dimMethod: 20, dimProtocol: 20, dimTLS: 20, dimStatus: 60,
	dimBrowser: 50, dimOS: 50, dimDevice: 10, dimCountry: 250, dimCrawler: 50,
}

// sketchDims are the lists with a Visitors column.
var sketchDims = map[int]bool{
	dimPage: true, dimNotFound: true, dimReferrer: true, dimBrowser: true, dimOS: true, dimDevice: true,
	dimCountry: true,
}

// Unique visitors can't be added across hours, so every count of them is a
// HyperLogLog sketch (sketch.HLL).
const (
	// totalPrecision: 4096 registers, about 1.6% error, for a source's
	// visitors per hour or bucket.
	totalPrecision = 12
	// keyPrecision: 256 registers, about 6.5% error, per row of a top list
	// (a path's or a country's visitors), where hundreds are kept per hour.
	keyPrecision = 8
)

// totalsAgg is one source and host's counts for a bucket.
type totalsAgg struct {
	requests, bytes        int64
	s2, s3, s4, s5, sOther int64
	notFound, bots         int64
	// pageViews is unknown (viewsUnknown) once an hour summarised before it
	// was counted is in.
	pageViews    int64
	viewsUnknown bool
	with         [withCount]int64
	hist         []int64
	visitors     *sketch.HLL
	// format is the encoded fieldMap of most of the requests
	// (formatWeight of them); formats are the others seen (see formatText).
	format                     string
	formatWeight               int64
	formats                    map[string]bool
	service, hostName, cluster string
	namespace                  string
}

// keyAgg is one row of a top list.
type keyAgg struct {
	hits, bytes, e5, referred int64
	lastSeen                  time.Time
	extra                     string
	visitors                  *sketch.HLL
}

type srcHost struct{ src, host string }

type bucketKey struct {
	bucket time.Time
	src    string
	host   string
}

// keySet is a window's top lists by dimension and key.
type keySet map[int]map[string]*keyAgg

// rollup is what a scan or a set of stored rows says about a window:
// counts per bucket, and top lists for the whole window.
type rollup struct {
	totals   map[bucketKey]*totalsAgg
	keys     map[srcHost]keySet
	rowsRead int64
	// partial: part of the window couldn't be read (see runScan).
	partial bool
}

// fieldMap is a source's format: the dialect and each field's alias.
type fieldMap struct {
	Dialect string            `json:"dialect"`
	Fields  map[string]string `json:"fields"`
	// Others are the further aliases some requests used, which a search for
	// all of them needs, and the one a forwarded address came from.
	Others map[string][]string `json:"others,omitempty"`
	// Private: most requests came from private addresses, and no forwarded
	// one was logged.
	Private bool `json:"private,omitempty"`
}

func newRollup() *rollup {
	return &rollup{totals: map[bucketKey]*totalsAgg{}, keys: map[srcHost]keySet{}}
}

// merge adds other (another slice of the same scan, not yet finished) to r.
func (r *rollup) merge(other *rollup) {
	for key, totals := range other.totals {
		if existing := r.totals[key]; existing != nil {
			existing.merge(totals)
		} else {
			r.totals[key] = totals
		}
	}
	for sh, set := range other.keys {
		target := r.keys[sh]
		if target == nil {
			r.keys[sh] = set
			continue
		}
		for dim, list := range set {
			for key, agg := range list {
				target.add(dim, key, agg)
			}
		}
	}
	r.rowsRead += other.rowsRead
	r.partial = r.partial || other.partial
}

func newTotals() *totalsAgg {
	return &totalsAgg{hist: make([]int64, len(durationBoundsMs)+1), visitors: sketch.NewHLL(totalPrecision)}
}

func (t *totalsAgg) merge(other *totalsAgg) {
	t.requests += other.requests
	t.bytes += other.bytes
	t.s2 += other.s2
	t.s3 += other.s3
	t.s4 += other.s4
	t.s5 += other.s5
	t.sOther += other.sOther
	t.notFound += other.notFound
	t.bots += other.bots
	t.pageViews += other.pageViews
	t.viewsUnknown = t.viewsUnknown || other.viewsUnknown
	for i := range t.with {
		t.with[i] += other.with[i]
	}
	for i := range t.hist {
		if i < len(other.hist) {
			t.hist[i] += other.hist[i]
		}
	}
	t.visitors.Merge(other.visitors)
	for format := range other.formats {
		t.noteFormat(format)
	}
	if other.format != t.format {
		t.noteFormat(t.format)
		t.noteFormat(other.format)
	}
	// A source's format is that of most of its requests.
	if other.formatWeight > t.formatWeight {
		t.format = other.format
		t.formatWeight = other.formatWeight
	}
	t.service = firstNonEmpty(t.service, other.service)
	t.hostName = firstNonEmpty(t.hostName, other.hostName)
	t.cluster = firstNonEmpty(t.cluster, other.cluster)
	t.namespace = firstNonEmpty(t.namespace, other.namespace)
}

func (t *totalsAgg) noteFormat(format string) {
	if format == "" {
		return
	}
	if t.formats == nil {
		t.formats = map[string]bool{}
	}
	t.formats[format] = true
}

// formatText is format, completed with the aliases only the other formats
// seen have.
func (t *totalsAgg) formatText() string {
	if len(t.formats) == 0 || t.format == "" {
		return t.format
	}
	main := decodeFormat(t.format)
	others := main.used()
	for text := range t.formats {
		for field, aliases := range decodeFormat(text).used() {
			others[field] = append(others[field], aliases...)
		}
	}
	main.setOthers(others)
	return main.encode()
}

func (k *keyAgg) merge(other *keyAgg) {
	k.hits += other.hits
	k.bytes += other.bytes
	k.e5 += other.e5
	k.referred += other.referred
	if other.lastSeen.After(k.lastSeen) {
		k.lastSeen = other.lastSeen
	}
	k.extra = firstNonEmpty(k.extra, other.extra)
	if other.visitors != nil {
		if k.visitors == nil {
			k.visitors = sketch.NewHLL(other.visitors.Precision())
		}
		k.visitors.Merge(other.visitors)
	}
}

func (s keySet) add(dim int, key string, agg *keyAgg) {
	list := s[dim]
	if list == nil {
		list = map[string]*keyAgg{}
		s[dim] = list
	}
	if existing := list[key]; existing != nil {
		existing.merge(agg)
		return
	}
	copied := *agg
	if agg.visitors != nil {
		copied.visitors = sketch.NewHLL(agg.visitors.Precision())
		copied.visitors.Merge(agg.visitors)
	}
	list[key] = &copied
}

// truncate keeps each list's limit most-hit rows.
func (s keySet) truncate(limitFor func(dim int) int) {
	for dim, list := range s {
		limit := limitFor(dim)
		if limit <= 0 || len(list) <= limit {
			continue
		}
		for _, key := range topKeys(list, len(list))[limit:] {
			delete(list, key)
		}
	}
}

// topKeys is list's keys, most hits first (ties by key), at most n.
func topKeys(list map[string]*keyAgg, n int) []string {
	keys := make([]string, 0, len(list))
	for key := range list {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := list[keys[i]], list[keys[j]]
		if a.hits != b.hits {
			return a.hits > b.hits
		}
		return keys[i] < keys[j]
	})
	if len(keys) > n {
		keys = keys[:n]
	}
	return keys
}

// finish turns a scan's raw lists into stored ones: User-Agents into
// crawlers, browsers, systems and devices, address prefixes into countries (none
// without a database), and hosts past maxHostsPerSource into otherHost.
func (r *rollup) finish(geo *geoip.CountryDB, excludeBots bool) {
	r.cleanText()
	for sh, set := range r.keys {
		if uas := set[dimUA]; uas != nil {
			for ua, agg := range uas {
				bot := agg.extra == "true"
				if bot {
					crawler := stripExtra(agg)
					crawler.visitors = nil
					set.add(dimCrawler, useragent.CrawlerName(ua), crawler)
				}
				if bot && excludeBots {
					continue
				}
				parsed := useragent.Parse(ua, bot)
				set.add(dimBrowser, parsed.Browser, stripExtra(agg))
				set.add(dimOS, parsed.OS, stripExtra(agg))
				set.add(dimDevice, parsed.Device, stripExtra(agg))
			}
			delete(set, dimUA)
		}
		if prefixes := set[dimPrefix]; prefixes != nil {
			for prefix, agg := range prefixes {
				if country := geo.Lookup(prefix); country != "" {
					set.add(dimCountry, country, stripExtra(agg))
				}
			}
			delete(set, dimPrefix)
		}
		if ips := set[dimIP]; ips != nil {
			for _, agg := range ips {
				agg.extra = geo.Lookup(agg.extra)
			}
		}
		r.keys[sh] = set
	}
	r.foldHosts()
	for _, set := range r.keys {
		set.truncate(func(dim int) int { return keyLimits[dim] })
	}
}

// cleanText makes every host and key one Postgres can store in a primary
// key (storedText), adding up what becomes the same. The scan already cuts
// them by characters; bytes and NULs are left.
func (r *rollup) cleanText() {
	for key, totals := range r.totals {
		if host := storedText(key.host, maxHostBytes); host != key.host {
			delete(r.totals, key)
			mergeInto(r.totals, bucketKey{key.bucket, key.src, host}, totals)
		}
	}
	for sh, set := range r.keys {
		for dim, list := range set {
			if dim == dimUA {
				continue
			}
			for key, agg := range list {
				if stored := storedText(key, maxKeyBytes); stored != key {
					delete(list, key)
					set.add(dim, stored, agg)
				}
			}
		}
		if host := storedText(sh.host, maxHostBytes); host != sh.host {
			delete(r.keys, sh)
			target := srcHost{sh.src, host}
			if r.keys[target] == nil {
				r.keys[target] = keySet{}
			}
			for dim, list := range set {
				for key, agg := range list {
					r.keys[target].add(dim, key, agg)
				}
			}
		}
	}
}

// storedText is value without NULs, which Postgres text can't hold, cut to
// at most limit bytes between characters.
func storedText(value string, limit int) string {
	value = strings.ReplaceAll(value, "\x00", "")
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}

// foldHosts merges each source's hosts past its maxHostsPerSource busiest
// (over the whole window) into otherHost.
func (r *rollup) foldHosts() {
	requests := map[string]map[string]int64{}
	for key, totals := range r.totals {
		if requests[key.src] == nil {
			requests[key.src] = map[string]int64{}
		}
		requests[key.src][key.host] += totals.requests
	}
	keep := map[srcHost]bool{}
	for src, hosts := range requests {
		names := make([]string, 0, len(hosts))
		for host := range hosts {
			names = append(names, host)
		}
		sort.Slice(names, func(i, j int) bool {
			if hosts[names[i]] != hosts[names[j]] {
				return hosts[names[i]] > hosts[names[j]]
			}
			return names[i] < names[j]
		})
		for i, host := range names {
			if i < maxHostsPerSource || host == "" {
				keep[srcHost{src, host}] = true
			}
		}
	}
	for key, totals := range r.totals {
		if keep[srcHost{key.src, key.host}] {
			continue
		}
		delete(r.totals, key)
		folded := bucketKey{key.bucket, key.src, otherHost}
		if existing := r.totals[folded]; existing != nil {
			existing.merge(totals)
		} else {
			r.totals[folded] = totals
		}
	}
	for sh, set := range r.keys {
		if keep[sh] {
			continue
		}
		delete(r.keys, sh)
		folded := srcHost{sh.src, otherHost}
		target := r.keys[folded]
		if target == nil {
			target = keySet{}
			r.keys[folded] = target
		}
		for dim, list := range set {
			for key, agg := range list {
				target.add(dim, key, agg)
			}
		}
	}
}

// formatOf is the source format a totals row's aliases show.
func formatOf(aliases map[string]int) fieldMap {
	fields := map[string]string{}
	for name, index := range aliases {
		if alias := aliasName(name, index); alias != "" {
			fields[name] = alias
		}
	}
	return fieldMap{Dialect: dialectOf(aliases), Fields: fields}
}

// dialectOf names the log format from which aliases a source's requests
// used: the status field's name is distinct per server.
func dialectOf(aliases map[string]int) string {
	status := aliases[fieldStatus]
	switch {
	case status == aliasFromEnvoy:
		return "Envoy (text)"
	case status >= aliasFromText:
		if aliases[fieldUA] >= aliasFromText {
			return "combined (text)"
		}
		return "common (text)"
	case status >= aliasFromMessage:
		return "JSON in message"
	}
	switch aliasName(fieldStatus, status) {
	case fieldStatus:
		return "OTel names"
	case "response_code":
		return "JSON (Envoy)"
	case "DownstreamStatus":
		return "JSON (Traefik)"
	case "sc_status":
		return "W3C (IIS)"
	case "status":
		switch aliasName(fieldBytes, aliases[fieldBytes]) {
		case "body_bytes_sent":
			return "combined"
		case "bytes_sent":
			if aliases[fieldUA] == 0 {
				return "common"
			}
			return "combined"
		}
	}
	if status == 0 {
		return ""
	}
	return "fields"
}

// encodeFormat is a totals row's format: aliases are each field's most used
// alias, used all of them.
func encodeFormat(aliases map[string]int, used map[string][]int, private bool) string {
	format := formatOf(aliases)
	format.Private = private
	others := map[string][]string{}
	for field, indexes := range used {
		for _, index := range indexes {
			if alias := aliasName(field, index); alias != "" {
				others[field] = append(others[field], alias)
			}
		}
	}
	format.setOthers(others)
	return format.encode()
}

// used is every alias of each field, the most used one first.
func (f fieldMap) used() map[string][]string {
	all := map[string][]string{}
	for field, alias := range f.Fields {
		all[field] = append(all[field], alias)
	}
	for field, aliases := range f.Others {
		all[field] = append(all[field], aliases...)
	}
	return all
}

// setOthers keeps what used has beyond Fields, once each and in a fixed order.
func (f *fieldMap) setOthers(used map[string][]string) {
	f.Others = nil
	for field, aliases := range used {
		aliases = slices.DeleteFunc(slices.Clone(aliases), func(alias string) bool { return alias == f.Fields[field] })
		slices.Sort(aliases)
		if aliases = slices.Compact(aliases); len(aliases) > 0 {
			if f.Others == nil {
				f.Others = map[string][]string{}
			}
			f.Others[field] = aliases
		}
	}
}

func (f fieldMap) encode() string {
	data, err := json.Marshal(f)
	if err != nil {
		return ""
	}
	return string(data)
}

func decodeFormat(text string) fieldMap {
	var format fieldMap
	if text != "" {
		_ = json.Unmarshal([]byte(text), &format)
	}
	if format.Fields == nil {
		format.Fields = map[string]string{}
	}
	return format
}

// sourceKey is the stored id of an identity key (as the ingestion status
// stores it, so both name a source the same).
func sourceKey(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:16])
}

// identityParts describes an identity key: how it was identified, the
// attributes it came from (in display order) and a default display name.
func identityParts(identity string) (by string, attributes [][2]string, name string) {
	parts := strings.Split(identity, "\n")
	switch parts[0] {
	case "source":
		if len(parts) >= 2 {
			return "obzly_source", [][2]string{{"obzly_source", parts[1]}}, parts[1]
		}
	case "k8s":
		if len(parts) >= 5 {
			attributes = [][2]string{}
			if parts[1] != "" {
				attributes = append(attributes, [2]string{"k8s_cluster_name", parts[1]})
			}
			attributes = append(attributes, [2]string{"k8s_namespace_name", parts[2]},
				[2]string{"k8s_" + parts[3] + "_name", parts[4]})
			return "k8s_workload", attributes, parts[4]
		}
	case "service":
		if len(parts) >= 4 {
			attributes = [][2]string{{"service_name", parts[2]}}
			if parts[1] != "" {
				attributes = append(attributes, [2]string{"service_namespace", parts[1]})
			}
			name = parts[2]
			if parts[3] != "" {
				attributes = append(attributes, [2]string{"host_name", parts[3]})
				name += "@" + parts[3]
			}
			return "service", attributes, name
		}
	case "cluster":
		if len(parts) >= 2 {
			return "k8s_cluster", [][2]string{{"k8s_cluster_name", parts[1]}}, parts[1]
		}
	case "host":
		if len(parts) >= 2 {
			return "host", [][2]string{{"host_name", parts[1]}}, parts[1]
		}
	}
	return "unidentified", [][2]string{}, "unidentified"
}

func stripExtra(agg *keyAgg) *keyAgg {
	copied := *agg
	copied.extra = ""
	return &copied
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

package mcp_server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Real user monitoring (RUM) tools: what visitors' browsers reported, the data
// behind the Real users page. They call their routes directly instead of as
// query jobs (tools_insight_jobs.go): 7d and 30d are read from summaries, and
// raw events are read a day at a time for one app, for at most 30 s.
//
// Page names, URLs, error text and releases are typed by anonymous strangers,
// so every string of a RUM answer goes through rumCleaner, whatever its field.

// rumArgs are what every RUM read takes.
type rumArgs struct {
	projectArgs
	App         string `json:"app,omitempty"         jsonschema:"Web app id or exact name (rum_apps). Optional when the project has one."`
	Range       string `json:"range,omitempty"       jsonschema:"1h, 24h (default), 7d or 30d, ending now"`
	Since       string `json:"since,omitempty"       jsonschema:"Alias of range"`
	FilterType  string `json:"filterType,omitempty"  jsonschema:"With filterValue: page, browser, device, country or release"`
	FilterValue string `json:"filterValue,omitempty" jsonschema:"Only this value, as rum_overview shows it (a browser without its version)"`
}

type rumPageArgs struct {
	Limit  int    `json:"limit,omitempty"  jsonschema:"Max per page (default 50, max 100)"`
	Cursor string `json:"cursor,omitempty" jsonschema:"nextCursor from the previous page (same other arguments)"`
}

type rumAppsArgs struct {
	projectArgs
}

type rumOverviewArgs struct {
	rumArgs
	Top           int  `json:"top,omitempty"           jsonschema:"Rows per list (default 5, max 10)"`
	IncludeSeries bool `json:"includeSeries,omitempty" jsonschema:"Also return views, errors and p75s over time"`
}

type rumPagesArgs struct {
	rumArgs
	rumPageArgs
	Page string `json:"page,omitempty" jsonschema:"Only this page, in detail: totals, vitals, the parts of its LCP and its requests."`
}

type rumErrorsArgs struct {
	rumArgs
	rumPageArgs
}

type rumErrorArgs struct {
	rumArgs
	Group string `json:"group" jsonschema:"Error group from rum_errors"`
}

type rumSessionsArgs struct {
	rumArgs
	rumPageArgs
}

// rumSessionArgs has no filter: a session is always shown whole.
type rumSessionArgs struct {
	projectArgs
	App       string `json:"app,omitempty"    jsonschema:"Web app id or exact name (rum_apps). Optional when the project has one."`
	Range     string `json:"range,omitempty"  jsonschema:"The range it was listed with: 1h, 24h (default), 7d or 30d"`
	Since     string `json:"since,omitempty"  jsonschema:"Alias of range"`
	SessionID string `json:"sessionId"        jsonschema:"Session id from rum_sessions or rum_error"`
	Limit     int    `json:"limit,omitempty"  jsonschema:"Max events per page, in order (default 100, max 500)"`
	Cursor    string `json:"cursor,omitempty" jsonschema:"nextCursor from the previous page (same other arguments)"`
}

// rumScope is one RUM read: the project, the web app and the range and filter.
type rumScope struct {
	site, project string
	app           map[string]any
	query         url.Values
}

// rumCleaner makes a RUM answer safe to show: hidden characters go, strings are
// capped, and null or empty becomes words, never 0.
type rumCleaner struct {
	// detail shows one error's message in full.
	detail bool
}

const (
	defaultRumRange = "24h"
	defaultRumTop   = 5
	maxRumTop       = 10
	maxRumRows      = 100
	maxRumEvents    = 500
	maxRumBuckets   = 200

	// Bytes shown of a visitor's text. A page or URL is kept whole (they are
	// at most 512 characters), so it can be passed back as a filter.
	maxRumText    = 200
	maxRumMessage = 300
	maxRumDetail  = 1024
	maxRumAddress = 1024
	maxRumStack   = 8192
	// maxAppsNamed bounds the names an error lists (a project has at most 20).
	maxAppsNamed = 20

	noData      = "no data"
	notReported = "not reported"

	rumUnits = "lcp, inp, fcp, ttfb: ms; cls: a score"

	rumSamplesNote = "The stack, browsers, devices, releases and sessions are from the newest day it was seen on, not " +
		"the whole range. So is the count of an error that isn't among the most frequent."
	rumPartialList = "This list is not complete: part of the range has no data yet, a storage limit removed some of " +
		"its events, or only the most frequent entries of an hour or of the range were kept. Entries can be missing " +
		"and counts too low."
)

// visitorNote is what the RUM tools say before untrustedNote.
const visitorNote = " Page names, URLs, errors and releases are typed by anonymous visitors' browsers and can be " +
	"faked."

var (
	errNoRumApp = errors.New("this project has no web app yet, so no visitor data: a project admin adds one on the " +
		"Real users page and puts its script in the website")
	errRumRange = errors.New("range must be 1h, 24h, 7d or 30d")
	// errRumSiteOutdated: the Site has no RUM routes.
	errRumSiteOutdated = &callError{kind: "site_404", message: "this site doesn't have real user monitoring yet: " +
		"its Obzly needs an upgrade to v1.3.7 or later"}

	rumRanges      = map[string]string{"1h": "1h", "24h": "24h", "1d": "24h", "7d": "7d", "30d": "30d"}
	rumFilterTypes = []string{"page", "browser", "device", "country", "release"}
	rumGroupID     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	rumSessionID   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// browserVersion ends a session's browser ("Firefox 128"); filters take the name.
	browserVersion = regexp.MustCompile(` \d+$`)

	// rumAppKeys are what rum_apps shows: never the public key.
	rumAppKeys = []string{"id", "name", "enabled", "allowedOrigins", "sampleRate", "rateLimitsEnabled", "dailyLimit",
		"traceEnabled", "traceOrigins", "waitForConsent", "rememberSession", "countryEnabled", "createdAt",
		"lastEventAt", "eventsToday", "bytesToday", "refusedToday"}
	rumBreakdowns    = []string{"pages", "errors", "requests", "browsers", "devices", "countries", "releases"}
	rumSeriesColumns = []string{"time", "views", "errors", "lcp", "inp", "cls"}
	// rumDimensionKeys name something about a visitor: empty or null is not reported.
	rumDimensionKeys = map[string]bool{"key": true, "browser": true, "device": true, "country": true, "release": true,
		"firstSeen": true, "stack": true, "lcpElement": true}
)

func init() {
	allowSiteCalls(http.MethodGet,
		"/projects/{project}/rum/apps", "/projects/{project}/rum/overview", "/projects/{project}/rum/pages",
		"/projects/{project}/rum/page", "/projects/{project}/rum/errors", "/projects/{project}/rum/errors/{group}",
		"/projects/{project}/rum/sessions", "/projects/{project}/rum/sessions/{session}",
	)
}

func (t *toolSet) registerRum(server *mcp.Server, add func(name, description string) *mcp.Tool) {
	mcp.AddTool(server, add("rum_apps",
		"Web apps that send real user monitoring (RUM) data from visitors' browsers: allowed sites, share of "+
			"sessions kept, limits, last event, and today's events and refusals. Use it first, and when browser "+
			"data seems missing."+untrustedNote),
		wrap("rum_apps", untrusted(t.rumApps)))
	mcp.AddTool(server, add("rum_overview",
		"What visitors of a web app experienced: views, sessions, sessions with errors, requests and failures "+
			"against the window before, Web Vitals (p75 and how many were good, needs improvement or poor), the "+
			"slowest pages and requests, and the top errors, browsers, devices, countries and releases. Use it to see whether a site "+
			"is slow or broken for users."+visitorNote+untrustedNote),
		wrap("rum_overview", untrusted(t.rumOverview)))
	mcp.AddTool(server, add("rum_pages",
		"Pages of a web app, most viewed first (at most 100), with p75 LCP, INP, CLS and TTFB and sessions with "+
			"errors; or one page in detail (page): why its LCP is slow and which requests it makes."+paged+
			visitorNote+untrustedNote),
		wrap("rum_pages", untrusted(t.rumPages)))
	mcp.AddTool(server, add("rum_errors",
		"Uncaught JavaScript errors of a web app, grouped, most frequent first (at most 100): count, sessions, "+
			"page and whether first seen in the last 24 h. rum_error has the stack."+paged+visitorNote+untrustedNote),
		wrap("rum_errors", untrusted(t.rumErrors)))
	mcp.AddTool(server, add("rum_error",
		"One JavaScript error group: message, a sample stack, the browsers, devices and releases it happens in, "+
			"and recent sessions with it (for 7d and 30d, from the newest day it was seen on)."+visitorNote+untrustedNote),
		wrap("rum_error", untrusted(t.rumError)))
	mcp.AddTool(server, add("rum_sessions",
		"Recent visitor sessions of a web app, newest first: duration, views, errors, browser, device, country "+
			"and release. Reads at most the latest 24 h."+paged+visitorNote+untrustedNote),
		wrap("rum_sessions", untrusted(t.rumSessions)))
	mcp.AddTool(server, add("rum_session",
		"What happened in one visitor session, in order: views, vitals, errors and requests. A request's traceId "+
			"opens its backend trace with get_trace (around = the event's time)."+paged+visitorNote+untrustedNote),
		wrap("rum_session", untrusted(t.rumSession)))
}

func (t *toolSet) rumApps(ctx context.Context, user *users_models.User, args rumAppsArgs) (any, error) {
	projectID, err := t.resolveProject(ctx, user, args.projectArgs)
	if err != nil {
		return nil, err
	}
	apps, warning, err := t.rumAppList(ctx, user, args.Site, projectID)
	if err != nil {
		return nil, err
	}
	links := t.links(args.Site, projectID)
	shown := make([]map[string]any, 0, len(apps))
	for _, app := range apps {
		entry := make(map[string]any, len(rumAppKeys)+1)
		for _, key := range rumAppKeys {
			if value, ok := app[key]; ok {
				entry[key] = rumCleaner{}.clean(key, value)
			}
		}
		addLink(entry, "uiUrl", links.rum(asString(app["id"]), "overview"))
		shown = append(shown, entry)
	}
	result := listResult("apps", shown, len(shown), maxRumRows, nil)
	if warning != "" {
		result["clientIpWarning"] = rumCleaner{}.text("message", warning)
	}
	if len(shown) == 0 {
		result["note"] = errNoRumApp.Error()
	}
	return result, nil
}

func (t *toolSet) rumOverview(ctx context.Context, user *users_models.User, args rumOverviewArgs) (any, error) {
	scope, err := t.rumScope(ctx, user, args.rumArgs)
	if err != nil {
		return nil, err
	}
	var overview map[string]any
	if err := t.rumCall(ctx, user, scope, "/overview", nil, &overview); err != nil {
		return nil, err
	}
	result := scope.result()
	addRumOverview(result, overview, clampLimit(args.Top, defaultRumTop, maxRumTop), args.IncludeSeries)
	addLink(result, "uiUrl", t.rumLink(scope, "overview"))
	return result, nil
}

func (t *toolSet) rumPages(ctx context.Context, user *users_models.User, args rumPagesArgs) (any, error) {
	page := strings.TrimSpace(args.Page)
	if page != "" && strings.EqualFold(strings.TrimSpace(args.FilterType), "page") {
		return nil, errors.New("page already picks the page - drop the page filter")
	}
	scope, err := t.rumScope(ctx, user, args.rumArgs)
	if err != nil {
		return nil, err
	}
	if page != "" {
		return t.rumPageDetail(ctx, user, scope, page)
	}
	var response struct {
		Pages   []any `json:"pages"`
		Other   any   `json:"other"`
		Partial bool  `json:"partial"`
	}
	if err := t.rumCall(ctx, user, scope, "/pages", nil, &response); err != nil {
		return nil, err
	}
	extra := scope.result()
	extra["units"] = rumUnits
	addLink(extra, "uiUrl", t.rumLink(scope, "pages"))
	addRumPartial(extra, response.Partial)
	if other, ok := (rumCleaner{}).clean("other", response.Other).(map[string]any); ok {
		delete(other, "page")
		extra["otherPages"] = other
	}
	return rumPaged("rum_pages", "pages", scope, response.Pages, args.rumPageArgs, extra)
}

func (t *toolSet) rumErrors(ctx context.Context, user *users_models.User, args rumErrorsArgs) (any, error) {
	scope, err := t.rumScope(ctx, user, args.rumArgs)
	if err != nil {
		return nil, err
	}
	var response struct {
		Errors  []any `json:"errors"`
		Partial bool  `json:"partial"`
	}
	if err := t.rumCall(ctx, user, scope, "/errors", nil, &response); err != nil {
		return nil, err
	}
	extra := scope.result()
	addLink(extra, "uiUrl", t.rumLink(scope, "errors"))
	addRumPartial(extra, response.Partial)
	return rumPaged("rum_errors", "errors", scope, response.Errors, args.rumPageArgs, extra)
}

func (t *toolSet) rumError(ctx context.Context, user *users_models.User, args rumErrorArgs) (any, error) {
	group := strings.TrimSpace(args.Group)
	if !rumGroupID.MatchString(group) {
		return nil, errors.New("group must be an error group from rum_errors")
	}
	scope, err := t.rumScope(ctx, user, args.rumArgs)
	if err != nil {
		return nil, err
	}
	var response map[string]any
	if err := t.rumCall(ctx, user, scope, "/errors/"+group, nil, &response); err != nil {
		return nil, rumNotFound(err, "no such error group in this range - pass the app and range rum_errors was "+
			"called with")
	}
	cleaner := rumCleaner{detail: true}
	result := scope.result()
	for _, key := range []string{"error", "stack", "browsers", "devices", "releases", "sessions"} {
		if value, ok := response[key]; ok {
			result[key] = cleaner.clean(key, value)
		}
	}
	if window := scope.query.Get("range"); window == "7d" || window == "30d" {
		result["note"] = rumSamplesNote
	}
	addLink(result, "uiUrl", t.rumLink(scope, "errors"))
	return result, nil
}

// rumSessions pages with the Site's cursor. A page cut to fit the result limit
// is read again and continued from where it was cut, so no session is skipped.
func (t *toolSet) rumSessions(ctx context.Context, user *users_models.User, args rumSessionsArgs) (any, error) {
	scope, err := t.rumScope(ctx, user, args.rumArgs)
	if err != nil {
		return nil, err
	}
	filter := scope.filter()
	position, err := decodeCursor("rum_sessions", filter, strings.TrimSpace(args.Cursor))
	if err != nil {
		return nil, err
	}
	limit := clampLimit(args.Limit, defaultRows, maxRumRows)
	var response struct {
		Sessions   []any  `json:"sessions"`
		NextCursor string `json:"nextCursor"`
		From       string `json:"from"`
	}
	if err := t.rumCall(ctx, user, scope, "/sessions", queryValues(map[string]string{
		"limit": strconv.Itoa(min(position.Offset+limit, maxRumRows)), "cursor": position.Next,
	}), &response); err != nil {
		return nil, err
	}

	rows := response.Sessions[min(position.Offset, len(response.Sessions)):]
	sessions, _ := rumCleaner{}.clean("sessions", rows).([]any)
	build := func(n int) map[string]any {
		result := scope.result()
		result["sessions"], result["returned"] = sessions[:n], n
		if response.From != "" {
			result["readFrom"] = rumCleaner{}.text("from", response.From)
		}
		addLink(result, "uiUrl", t.rumLink(scope, "sessions"))
		return result
	}
	kept := fitCount(len(sessions), func(n int) any { return build(n) })
	result := build(kept)
	next := pageCursor{Next: response.NextCursor}
	if kept < len(sessions) {
		next = pageCursor{Next: position.Next, Offset: position.Offset + kept}
	}
	if next.Next != "" || next.Offset > 0 {
		result["nextCursor"] = encodeCursor("rum_sessions", filter, next)
		result["note"] = "More sessions: call again with cursor=nextCursor and the same other arguments."
	}
	return result, nil
}

func (t *toolSet) rumSession(ctx context.Context, user *users_models.User, args rumSessionArgs) (any, error) {
	sessionID := strings.ToLower(strings.TrimSpace(args.SessionID))
	if !rumSessionID.MatchString(sessionID) {
		return nil, errors.New("sessionId must be a session id from rum_sessions or rum_error")
	}
	scope, err := t.rumScope(ctx, user, rumArgs{projectArgs: args.projectArgs, App: args.App,
		Range: args.Range, Since: args.Since})
	if err != nil {
		return nil, err
	}
	var response struct {
		Session   map[string]any   `json:"session"`
		Events    []map[string]any `json:"events"`
		Truncated bool             `json:"truncated"`
	}
	if err := t.rumCall(ctx, user, scope, "/sessions/"+sessionID, nil, &response); err != nil {
		return nil, rumNotFound(err, "no such session in this range - pass the app and range it was listed with; "+
			"sessions are kept for 14 days")
	}
	events := make([]map[string]any, 0, len(response.Events))
	for _, event := range response.Events {
		events = append(events, rumEvent(event))
	}
	filter := append(scope.filter(), sessionID)
	page, offset, err := pageOf("rum_session", filter, strings.TrimSpace(args.Cursor), events,
		clampLimit(args.Limit, defaultSpans, maxRumEvents))
	if err != nil {
		return nil, err
	}
	extra := scope.result()
	extra["session"] = rumCleaner{}.clean("session", response.Session)
	if response.Truncated {
		extra["moreEventsNotReturned"] = true
	}
	addLink(extra, "uiUrl", t.rumLink(scope, "sessions"))
	return pageResult("rum_session", filter, "events", page, offset, len(events), extra), nil
}

func (t *toolSet) rumPageDetail(
	ctx context.Context, user *users_models.User, scope *rumScope, page string,
) (any, error) {
	var response struct {
		Overview   map[string]any `json:"overview"`
		LCPParts   any            `json:"lcpParts"`
		LCPElement any            `json:"lcpElement"`
		Requests   any            `json:"requests"`
	}
	if err := t.rumCall(ctx, user, scope, "/page", url.Values{"page": {page}}, &response); err != nil {
		return nil, err
	}
	result := scope.result()
	addRumOverview(result, response.Overview, maxRumTop, false)
	// The list of pages would only be this one.
	delete(result, "pages")
	result["page"] = rumCleaner{}.text("page", page)
	result["lcpParts"] = rumCleaner{}.clean("lcpParts", response.LCPParts)
	result["lcpElement"] = rumCleaner{}.clean("lcpElement", response.LCPElement)
	if response.LCPElement == nil && response.Overview["pages"] == nil {
		// Over 24 h it isn't kept, which is not the same as not reported.
		result["lcpElement"] = noData
	}
	result["requests"] = topOf(rumCleaner{}.clean("requests", response.Requests), maxRumTop)
	addLink(result, "uiUrl", t.rumLink(scope, "pages"))
	return result, nil
}

// rumScope checks the arguments and finds the project and its web app. The list
// of web apps is read even when app is an id: it tells an older Site and an
// unknown app apart from a page, error or session that isn't there.
func (t *toolSet) rumScope(ctx context.Context, user *users_models.User, args rumArgs) (*rumScope, error) {
	given := strings.ToLower(strings.TrimSpace(orDefault(args.Range, args.Since)))
	window, ok := rumRanges[orDefault(given, defaultRumRange)]
	if !ok {
		return nil, errRumRange
	}
	filterType := strings.ToLower(strings.TrimSpace(args.FilterType))
	if (filterType == "") != (args.FilterValue == "") {
		return nil, errors.New("filterType and filterValue go together")
	}
	if filterType != "" && !slices.Contains(rumFilterTypes, filterType) {
		return nil, errors.New("filterType must be " + strings.Join(rumFilterTypes, ", "))
	}
	if err := checkRumFilterValue(filterType, args.FilterValue); err != nil {
		return nil, err
	}
	projectID, err := t.resolveProject(ctx, user, args.projectArgs)
	if err != nil {
		return nil, err
	}
	apps, _, err := t.rumAppList(ctx, user, args.Site, projectID)
	if err != nil {
		return nil, err
	}
	app, err := pickRumApp(apps, strings.TrimSpace(args.App))
	if err != nil {
		return nil, err
	}
	query := url.Values{"app": {asString(app["id"])}, "range": {window}}
	if filterType != "" {
		query.Set("filterType", filterType)
		query.Set("filterValue", args.FilterValue)
	}
	return &rumScope{site: args.Site, project: projectID, app: app, query: query}, nil
}

func (t *toolSet) rumAppList(
	ctx context.Context, user *users_models.User, site, projectID string,
) ([]map[string]any, string, error) {
	var response struct {
		Apps            []map[string]any `json:"apps"`
		ClientIPWarning string           `json:"clientIpWarning"`
	}
	if err := t.exec.siteCall(ctx, user, site, http.MethodGet, "/projects/"+projectID+"/rum/apps", nil, nil,
		&response); err != nil {
		return nil, "", rumRouteError(err)
	}
	return response.Apps, response.ClientIPWarning, nil
}

// rumCall reads one of the app's reports; extra adds to the shared query.
func (t *toolSet) rumCall(
	ctx context.Context, user *users_models.User, scope *rumScope, path string, extra url.Values, out any,
) error {
	query := url.Values{}
	for _, values := range []url.Values{scope.query, extra} {
		for name, value := range values {
			query[name] = value
		}
	}
	return t.exec.siteCall(ctx, user, scope.site, http.MethodGet, "/projects/"+scope.project+"/rum"+path, query, nil,
		out)
}

func (t *toolSet) rumLink(scope *rumScope, section string) string {
	return t.links(scope.site, scope.project).rum(scope.query.Get("app"), section)
}

// result starts a RUM result: which app and range it is about.
func (s *rumScope) result() map[string]any {
	app := map[string]any{"id": s.app["id"], "name": rumCleaner{}.clean("name", s.app["name"]),
		"sampleRate": s.app["sampleRate"]}
	if s.app["enabled"] == false {
		app["enabled"] = false
	}
	result := map[string]any{"app": app, "range": s.query.Get("range")}
	if s.query.Has("filterType") {
		result["filter"] = map[string]string{"type": s.query.Get("filterType"),
			"value": rumCleaner{}.text("page", s.query.Get("filterValue"))}
	}
	return result
}

// filter is what a cursor of this read is bound to.
func (s *rumScope) filter() []string {
	return []string{s.site, s.project, s.query.Encode()}
}

// pickRumApp is the app named by id or name, or the only one.
func pickRumApp(apps []map[string]any, wanted string) (map[string]any, error) {
	if len(apps) == 0 {
		return nil, errNoRumApp
	}
	if wanted == "" && len(apps) == 1 {
		return apps[0], nil
	}
	// Ids first: an app can be named like another one's id.
	if id, err := uuid.Parse(wanted); err == nil {
		for _, app := range apps {
			if asString(app["id"]) == id.String() {
				return app, nil
			}
		}
	}
	names := make([]string, 0, min(len(apps), maxAppsNamed))
	var named []map[string]any
	for _, app := range apps {
		name := asString(app["name"])
		shown := rumCleaner{}.text("name", name)
		// The name as rum_apps shows it works too, unless two look the same.
		if strings.EqualFold(name, wanted) || strings.EqualFold(shown, wanted) {
			named = append(named, app)
		}
		if len(names) < maxAppsNamed {
			names = append(names, strconv.Quote(shown))
		}
	}
	if wanted != "" && len(named) == 1 {
		return named[0], nil
	}
	if wanted != "" && len(named) > 1 {
		return nil, fmt.Errorf("%d web apps have the name %q: pass app with an id from rum_apps", len(named),
			short(wanted, 60))
	}
	// Project admins chose these names.
	list := strings.Join(names, ", ")
	if wanted == "" {
		return nil, fmt.Errorf("%sthis project has %d web apps: pass app with one of %s", untrustedErrorPrefix,
			len(apps), list)
	}
	return nil, fmt.Errorf("%sno web app %q in this project - it has %s", untrustedErrorPrefix, short(wanted, 60), list)
}

// checkRumFilterValue refuses what results show but no event has: it would
// match nothing and look like zero visitors.
func checkRumFilterValue(filterType, value string) error {
	switch value = strings.TrimSpace(value); {
	case value == notReported || value == noData:
		return fmt.Errorf("filterValue can't be %q: only reported values can be filtered on", value)
	case filterType == "browser" && browserVersion.MatchString(value):
		return errors.New("filterValue for a browser is its name without the version, as rum_overview shows it")
	}
	return nil
}

// addRumOverview adds an overview's figures to result, with top rows per list.
func addRumOverview(result, overview map[string]any, top int, series bool) {
	cleaner := rumCleaner{}
	result["units"] = rumUnits
	result["window"] = map[string]any{"from": cleaner.clean("from", overview["from"]),
		"to": cleaner.clean("to", overview["to"])}
	for _, key := range []string{"totals", "previous"} {
		result[key] = cleaner.clean(key, overview[key])
	}
	result["vitals"] = rumVitals(overview["vitals"])
	result["previousVitals"] = rumVitals(overview["previousVitals"])
	var notes []string
	missing := false
	for _, key := range rumBreakdowns {
		missing = missing || overview[key] == nil
		result[key] = topOf(cleaner.clean(key, overview[key]), top)
	}
	if overview["partial"] == true {
		result["partial"] = true
		notes = append(notes, "Part of the range has no data yet, or a storage limit removed some of its events, so "+
			"counts are too low.")
	}
	if missing {
		notes = append(notes, "Lists and LCP details with \"no data\" are not available for one page or filter over "+
			"more than 24 h: use range 24h or 1h.")
	}
	if series {
		points, _ := overview["series"].([]any)
		rows := make([][]any, 0, min(len(points), maxRumBuckets))
		// The newest buckets, when there are too many.
		for _, point := range points[max(0, len(points)-maxRumBuckets):] {
			values, _ := point.(map[string]any)
			row := make([]any, len(rumSeriesColumns))
			for i, column := range rumSeriesColumns {
				row[i] = cleaner.clean(column, values[column])
			}
			rows = append(rows, row)
		}
		result["series"] = map[string]any{"columns": rumSeriesColumns, "rows": rows,
			"bucketSeconds": overview["bucketSeconds"]}
	}
	if len(notes) > 0 {
		result["note"] = strings.Join(notes, " ")
	}
}

// addRumPartial says that a list doesn't hold everything of its range.
func addRumPartial(result map[string]any, partial bool) {
	if partial {
		result["partial"] = true
		result["partialNote"] = rumPartialList
	}
}

// rumVitals is the Web Vitals, with "no data" for one nobody measured.
func rumVitals(value any) any {
	vitals, ok := value.(map[string]any)
	if !ok {
		return noData
	}
	out := make(map[string]any, len(vitals))
	for name, dist := range vitals {
		values, _ := dist.(map[string]any)
		if numberOf(values["count"]) == 0 {
			out[name] = noData
			continue
		}
		out[name] = rumCleaner{}.clean(name, values)
	}
	return out
}

// rumEvent is a session's event without the fields its type doesn't have.
func rumEvent(event map[string]any) map[string]any {
	out := make(map[string]any, len(event))
	for key, value := range event {
		if value != nil && value != "" {
			out[key] = rumCleaner{}.clean(key, value)
		}
	}
	if status, ok := event["status"].(float64); ok && status == 0 {
		out["status"] = "network failure"
	}
	return out
}

// rumPaged is one page of a list the Site returns whole; null is a list it
// can't answer for this range and filter, not an empty one.
func rumPaged(
	tool, key string, scope *rumScope, rows []any, page rumPageArgs, extra map[string]any,
) (any, error) {
	if rows == nil {
		extra[key] = noData
		extra["note"] = "This list is not available with a filter over more than 24 h: use range 24h or 1h, or drop " +
			"the filter."
		return extra, nil
	}
	cleaned, _ := rumCleaner{}.clean(key, rows).([]any)
	filter := scope.filter()
	selected, offset, err := pageOf(tool, filter, strings.TrimSpace(page.Cursor), cleaned,
		clampLimit(page.Limit, defaultRows, maxRumRows))
	if err != nil {
		return nil, err
	}
	return pageResult(tool, filter, key, selected, offset, len(cleaned), extra), nil
}

// rumRouteError says a Site needs an upgrade when it has no such route: its
// answer for one is a bare "not found".
func rumRouteError(err error) error {
	var api *apiError
	if errors.As(err, &api) && api.status == http.StatusNotFound && api.message == "not found" {
		return errRumSiteOutdated
	}
	return err
}

// rumNotFound explains a 404 for an id; anything else stays as it is.
func rumNotFound(err error, message string) error {
	var api *apiError
	if errors.As(err, &api) && api.status == http.StatusNotFound {
		return &callError{kind: failureKind(err), message: message}
	}
	return err
}

// clean is value with every string in it cleaned; key says what it is.
func (c rumCleaner) clean(key string, value any) any {
	switch typed := value.(type) {
	case nil:
		if rumDimensionKeys[key] {
			return notReported
		}
		return noData
	case string:
		if typed == "" && rumDimensionKeys[key] {
			return notReported
		}
		return c.text(key, typed)
	case float64:
		return roundRum(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = c.clean(key, item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for name, item := range typed {
			out[name] = c.clean(name, item)
		}
		return out
	default:
		return value
	}
}

// text drops what a reader can't see (control, format and private characters
// can hide instructions) and caps the rest. Only a stack keeps its lines.
func (c rumCleaner) text(key, value string) string {
	limit := maxRumText
	switch key {
	case "message":
		limit = maxRumMessage
		if c.detail {
			limit = maxRumDetail
		}
	case "page", "url":
		limit = maxRumAddress
	case "stack":
		limit = maxRumStack
	}
	return short(strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			if key == "stack" {
				return r
			}
			return ' '
		case unicode.IsControl(r),
			unicode.In(r, unicode.Cf, unicode.Co, unicode.Zl, unicode.Zp, unicode.Variation_Selector,
				unicode.Other_Default_Ignorable_Code_Point):
			return -1
		default:
			return r
		}
	}, value), limit)
}

// roundRum keeps whole milliseconds and three decimals of small numbers (CLS).
func roundRum(value float64) float64 {
	if math.Abs(value) >= 100 {
		return math.Round(value)
	}
	return math.Round(value*1000) / 1000
}

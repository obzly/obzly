package mcp_server

import (
	"net/url"

	"obzly/internal/util/publicurl"
)

// uiLinks builds links into the web UI for one project, so an agent can hand
// the user the same view. The UI reads them from the query string
// (frontend/src/shared/lib/notificationLink.ts). Without PUBLIC_URL (or, on
// an enrolled Site, the control plane's address) there is no address to link
// to and every link is "".
type uiLinks struct {
	base, site, project string
}

// appLinkBase is publicurl.AppLinkBase; a test swaps it.
var appLinkBase = publicurl.AppLinkBase

// links is the link builder for a project; on a control plane the site is
// the one the tool was called for.
func (t *toolSet) links(site, projectID string) uiLinks {
	base, ownSite := appLinkBase()
	if base == "" || projectID == "" {
		return uiLinks{}
	}
	if t.exec.controlPlane {
		ownSite = site
	}
	return uiLinks{base: base, site: ownSite, project: projectID}
}

// search opens the Logs page with this query and window.
func (l uiLinks) search(query, from, to string) string {
	return l.url("search", "q", query, "from", from, "to", to)
}

// trace opens one trace; at is a time near it (its start).
func (l uiLinks) trace(traceID, at string) string {
	if traceID == "" {
		return ""
	}
	return l.url("traces", "trace", traceID, "at", at)
}

func (l uiLinks) dashboard(dashboardID string) string {
	if dashboardID == "" {
		return ""
	}
	return l.url("dashboards", "dashboard", dashboardID)
}

func (l uiLinks) incident(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	return l.url("incidents", "session", sessionID)
}

func (l uiLinks) alertRule(ruleID string) string {
	return l.url("alerts", "rule", ruleID)
}

// rum opens a section of a web app's Real users page: overview, pages, errors
// or sessions.
func (l uiLinks) rum(appID, section string) string {
	if appID == "" {
		return ""
	}
	return l.url("rum", "app", appID, "view", section)
}

// url is base/?site=…&project=…&tab=…&<params> (empty values left out).
func (l uiLinks) url(tab string, params ...string) string {
	if l.base == "" {
		return ""
	}
	query := url.Values{}
	if l.site != "" {
		query.Set("site", l.site)
	}
	query.Set("project", l.project)
	query.Set("tab", tab)
	for i := 0; i+1 < len(params); i += 2 {
		if params[i+1] != "" {
			query.Set(params[i], params[i+1])
		}
	}
	return l.base + "/?" + query.Encode()
}

// addLink sets result[key] to link when there is one.
func addLink(result map[string]any, key, link string) {
	if link != "" && result != nil {
		result[key] = link
	}
}

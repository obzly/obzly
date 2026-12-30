package mcp_server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	logs_core "obzly/internal/features/logs/core"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Saved queries: the log searches, SQL queries and PromQL a project keeps on
// its dashboards' panels - the queries the server stores (saved Logs-page
// searches live in each browser). Running one goes through search_logs,
// query_logs_sql or query_metrics, so it is a query job like a typed query,
// and the Site checks project access on every call.

const (
	savedKindSearch = "search"
	savedKindSQL    = "sql"
	savedKindPromQL = "promql"
	// savedIDSeparator joins a saved query's dashboard and panel ids.
	savedIDSeparator = ":"
)

type listSavedQueriesArgs struct {
	projectArgs
	Kind string `json:"kind,omitempty" jsonschema:"Only this kind: search (log search), sql or promql"`
	listPageArgs
}

type runSavedQueryArgs struct {
	projectArgs
	windowArgs
	SavedQueryID string            `json:"savedQueryId"        jsonschema:"id from list_saved_queries"`
	Variables    map[string]string `json:"variables,omitempty" jsonschema:"Dashboard variable values by key; unset ones use their default, else mean all"`
	Limit        int               `json:"limit,omitempty"     jsonschema:"search: logs per page (default 50, max 200)"`
	Fields       []string          `json:"fields,omitempty"    jsonschema:"search: only these custom fields, as search_logs"`
	Format       string            `json:"format,omitempty"    jsonschema:"search: json (default) or compact, as search_logs"`
	Cursor       string            `json:"cursor,omitempty"    jsonschema:"search: nextCursor from the previous page of this saved query"`
}

// savedQuery is one runnable panel.
type savedQuery struct {
	id, kind, name string
	dashboardID    string
	panel          map[string]any
}

func (t *toolSet) registerSaved(server *mcp.Server, add func(name, description string) *mcp.Tool) {
	mcp.AddTool(server, add("list_saved_queries",
		"A project's saved queries: the log searches, SQL and PromQL of its dashboard panels, with ids for "+
			"run_saved_query. Saved searches on the Logs page are kept in each browser and are not listed."+paged+
			untrustedNote),
		wrap("list_saved_queries", untrusted(t.listSavedQueries)))
	mcp.AddTool(server, add("run_saved_query",
		"Run a saved query by id over a window (default 1h): a search returns logs as search_logs does, sql "+
			"rows as query_logs_sql, promql series as query_metrics - including status running with a queryId "+
			"for get_query_result."+untrustedNote),
		wrap("run_saved_query", untrusted(t.runSavedQuery)))
}

func (t *toolSet) listSavedQueries(
	ctx context.Context, user *users_models.User, args listSavedQueriesArgs,
) (any, error) {
	projectID, err := t.resolveProject(ctx, user, args.projectArgs)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	if kind != "" && !slices.Contains([]string{savedKindSearch, savedKindSQL, savedKindPromQL}, kind) {
		return nil, errors.New("kind must be search, sql or promql")
	}
	var response struct {
		Dashboards []dashboardDefinition `json:"dashboards"`
	}
	if err := t.exec.siteCall(ctx, user, args.Site, http.MethodGet,
		"/projects/dashboards/"+projectID, nil, nil, &response); err != nil {
		return nil, err
	}
	links := t.links(args.Site, projectID)
	var listed []map[string]any
	for _, dashboard := range response.Dashboards {
		for _, saved := range dashboard.savedQueries() {
			if kind != "" && saved.kind != kind {
				continue
			}
			listed = append(listed, saved.summary(links))
		}
	}
	return pageNames("list_saved_queries", []any{args.projectArgs, kind}, args.listPageArgs, "savedQueries",
		listed, func(item map[string]any) string { return asString(item["name"]) }, nil)
}

func (t *toolSet) runSavedQuery(ctx context.Context, user *users_models.User, args runSavedQueryArgs) (any, error) {
	projectID, err := t.resolveProject(ctx, user, args.projectArgs)
	if err != nil {
		return nil, err
	}
	dashboardID, panelID, ok := strings.Cut(strings.TrimSpace(args.SavedQueryID), savedIDSeparator)
	if _, err := uuid.Parse(dashboardID); !ok || err != nil || panelID == "" {
		return nil, errors.New("savedQueryId must be an id from list_saved_queries")
	}
	var dashboard dashboardDefinition
	if err := t.exec.siteCall(ctx, user, args.Site, http.MethodGet,
		"/projects/dashboards/"+projectID+"/"+dashboardID, nil, nil, &dashboard); err != nil {
		return nil, err
	}
	var saved *savedQuery
	for _, candidate := range dashboard.savedQueries() {
		if candidate.id == args.SavedQueryID {
			saved = &candidate
			break
		}
	}
	if saved == nil {
		return nil, fmt.Errorf("no saved query %q - call list_saved_queries", args.SavedQueryID)
	}
	applyPanelVariables(saved.panel, dashboard.variableValues(args.Variables), dashboard.variableKeys())

	// Each kind runs through its tool, so the result, paging and jobs are that tool's.
	project := projectArgs{siteArg: args.siteArg, Project: projectID}
	var out any
	switch saved.kind {
	case savedKindSearch:
		query, err := panelQuery(saved.panel)
		if err != nil {
			return nil, err
		}
		out, err = t.searchLogs(ctx, user, searchLogsArgs{projectArgs: project, windowArgs: args.windowArgs,
			Limit: args.Limit, Fields: args.Fields, Format: args.Format, Cursor: args.Cursor, saved: query})
		if err != nil {
			return nil, err
		}
	case savedKindSQL:
		out, err = t.queryLogsSQL(ctx, user, logsSQLArgs{projectArgs: project, windowArgs: args.windowArgs,
			SQL: asString(saved.panel["sql"])})
	default:
		out, err = t.queryMetrics(ctx, user, promQLArgs{projectArgs: project, windowArgs: args.windowArgs,
			PromQL: asString(saved.panel["promQuery"])})
	}
	if err != nil {
		return nil, err
	}
	result, ok := out.(map[string]any)
	if !ok {
		return out, nil
	}
	result["savedQuery"] = map[string]any{"id": saved.id, "name": saved.name, "kind": saved.kind}
	addLink(result, "uiUrl", t.links(args.Site, projectID).dashboard(dashboardID))
	if _, more := result["nextCursor"]; more && saved.kind == savedKindSearch {
		result["note"] = strings.TrimSpace(asString(result["note"]) + " To page this saved search, call " +
			"run_saved_query again with the same savedQueryId and window and cursor=nextCursor.")
	}
	return result, nil
}

// dashboardDefinition is the part of a dashboard saved queries come from.
type dashboardDefinition struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Tabs  []struct {
		Title  string           `json:"title"`
		Panels []map[string]any `json:"panels"`
	} `json:"tabs"`
	Variables []struct {
		Key          string `json:"key"`
		DefaultValue string `json:"defaultValue"`
	} `json:"variables"`
}

func (d dashboardDefinition) savedQueries() []savedQuery {
	var out []savedQuery
	for _, tab := range d.Tabs {
		for _, panel := range tab.Panels {
			kind := savedKindOf(panel)
			panelID := asString(panel["id"])
			if kind == "" || panelID == "" {
				continue
			}
			name := d.Title + " / " + asString(panel["title"])
			out = append(out, savedQuery{id: d.ID + savedIDSeparator + panelID, kind: kind, name: name,
				dashboardID: d.ID, panel: panel})
		}
	}
	return out
}

// variableValues are the dashboard's variable defaults overridden by given.
func (d dashboardDefinition) variableValues(given map[string]string) map[string]string {
	values := map[string]string{}
	for _, variable := range d.Variables {
		if variable.DefaultValue != "" {
			values[variable.Key] = variable.DefaultValue
		}
	}
	for key, value := range given {
		values[key] = value
	}
	return values
}

func (d dashboardDefinition) variableKeys() map[string]bool {
	keys := map[string]bool{}
	for _, variable := range d.Variables {
		keys[variable.Key] = true
	}
	return keys
}

func (q savedQuery) summary(links uiLinks) map[string]any {
	entry := map[string]any{"id": q.id, "name": q.name, "kind": q.kind, "dashboardId": q.dashboardID}
	switch q.kind {
	case savedKindSQL:
		entry["sql"] = q.panel["sql"]
	case savedKindPromQL:
		entry["promql"] = q.panel["promQuery"]
	default:
		entry["query"] = q.panel["query"]
	}
	addLink(entry, "uiUrl", links.dashboard(q.dashboardID))
	return entry
}

// savedKindOf is the kind of query a panel runs ("" for span panels, which
// aggregate rather than query - query_dashboard_panel runs those).
func savedKindOf(panel map[string]any) string {
	switch orDefault(asString(panel["source"]), "logs") {
	case "logs":
		return savedKindSearch
	case "logs_sql":
		if strings.TrimSpace(asString(panel["sql"])) != "" {
			return savedKindSQL
		}
	case "metrics":
		if strings.TrimSpace(asString(panel["promQuery"])) != "" {
			return savedKindPromQL
		}
	}
	return ""
}

// panelQuery is a logs panel's condition tree (nil: every log, as an empty
// search).
func panelQuery(panel map[string]any) (*logs_core.QueryNode, error) {
	raw, ok := panel["query"]
	if !ok || raw == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var query logs_core.QueryNode
	if err := json.Unmarshal(encoded, &query); err != nil {
		return nil, &callError{kind: kindInternal, message: "this saved search's query can't be read"}
	}
	return &query, nil
}

package access_tokens

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// ToolsetInfo describes one group of MCP tools a token can be given.
type ToolsetInfo struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// TokenScope limits what a token or an OAuth grant reaches over MCP. Empty
// Sites or Projects mean every one the user can access.
type TokenScope struct {
	Sites    []string `json:"sites"`
	Projects []string `json:"projects"`
	// Toolsets the token is served; ToolsetAll (tokens from before toolsets
	// existed) is every toolset, including ones added later.
	Toolsets []string `json:"toolsets"`
}

const (
	ToolsetAll   = "all"
	ToolsetCore  = "core"
	ToolsetWrite = "write"

	maxScopeSites    = 50
	maxScopeProjects = 100
)

// Toolsets lists every toolset in display order; core is always granted.
var Toolsets = []ToolsetInfo{
	{ToolsetCore, "Core", "Sites and projects, logs (search, SQL, context, patterns and overviews), traces, " +
		"metrics, alerts and silences, data source health, long-running query results and whoami. Always on."},
	{"dashboards", "Dashboards", "Read dashboards, query their panels, and list and run saved queries " +
		"(dashboard panels)."},
	{"correlation", "Incidents", "Correlated sessions and their impact (error logs and spans per service)."},
	{"synthetics", "Synthetics", "Synthetic monitors and their status."},
	{"inventory", "Infrastructure", "The infrastructure inventory: assets, health and changes."},
	{"cost", "Cloud cost", "Cost summary, explorer, anomalies, budgets and recommendations."},
	{"posture", "Cloud posture", "Posture scores, findings and coverage."},
	{"ai_usage", "AI usage", "AI usage and AI budgets."},
	{"web_analytics", "Web analytics", "Web analytics reports from access logs."},
	{"rum", "Real users", "Real user monitoring: page speed, errors, requests and visitor sessions."},
	{ToolsetWrite, "Changes", "Create and end alert silences, create dashboards and add panels. Needs write " +
		"access, which is chosen when the token is created."},
}

var (
	scopeSitePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

	ErrInvalidScope = errors.New("invalid token scope")
)

// IsToolset reports whether name is a known toolset (not "all").
func IsToolset(name string) bool {
	return slices.ContainsFunc(Toolsets, func(t ToolsetInfo) bool { return t.Name == name })
}

// AllToolsets is every toolset name, in display order.
func AllToolsets() []string {
	names := make([]string, 0, len(Toolsets))
	for _, t := range Toolsets {
		names = append(names, t.Name)
	}
	return names
}

// ExpandToolsets turns a stored toolset list into the toolsets it grants:
// "all" is every one; an empty list (never written by this code) is core only.
func ExpandToolsets(toolsets []string) []string {
	if slices.Contains(toolsets, ToolsetAll) {
		return AllToolsets()
	}
	expanded := []string{ToolsetCore}
	for _, name := range toolsets {
		if name != ToolsetCore && IsToolset(name) && !slices.Contains(expanded, name) {
			expanded = append(expanded, name)
		}
	}
	return expanded
}

// NewScope validates a requested scope. Core is always included, write
// exactly when write access is granted.
func NewScope(sites, projects, toolsets []string, write bool) (TokenScope, error) {
	scope := TokenScope{Sites: []string{}, Projects: []string{}, Toolsets: []string{ToolsetCore}}
	for _, site := range sites {
		site = strings.TrimSpace(site)
		if !scopeSitePattern.MatchString(site) {
			return TokenScope{}, fmt.Errorf("%w: %q is not a site id", ErrInvalidScope, site)
		}
		if !slices.Contains(scope.Sites, site) {
			scope.Sites = append(scope.Sites, site)
		}
	}
	for _, project := range projects {
		id, err := uuid.Parse(strings.TrimSpace(project))
		if err != nil {
			return TokenScope{}, fmt.Errorf("%w: %q is not a project id", ErrInvalidScope, project)
		}
		if !slices.Contains(scope.Projects, id.String()) {
			scope.Projects = append(scope.Projects, id.String())
		}
	}
	if len(scope.Sites) > maxScopeSites || len(scope.Projects) > maxScopeProjects {
		return TokenScope{}, fmt.Errorf("%w: at most %d sites and %d projects", ErrInvalidScope, maxScopeSites,
			maxScopeProjects)
	}
	for _, name := range toolsets {
		name = strings.TrimSpace(name)
		if !IsToolset(name) {
			return TokenScope{}, fmt.Errorf("%w: unknown toolset %q", ErrInvalidScope, name)
		}
		if name != ToolsetWrite && !slices.Contains(scope.Toolsets, name) {
			scope.Toolsets = append(scope.Toolsets, name)
		}
	}
	if write {
		scope.Toolsets = append(scope.Toolsets, ToolsetWrite)
	}
	return scope, nil
}

// ParseScope reads a scope from its stored columns.
func ParseScope(sites, projects, toolsets string) TokenScope {
	return TokenScope{Sites: splitScopes(sites), Projects: splitScopes(projects), Toolsets: splitScopes(toolsets)}
}

// Restricted reports whether the scope limits sites or projects.
func (s TokenScope) Restricted() bool {
	return len(s.Sites) > 0 || len(s.Projects) > 0
}

// Columns is the scope as stored: sites, projects, toolsets.
func (s TokenScope) Columns() (string, string, string) {
	return strings.Join(s.Sites, " "), strings.Join(s.Projects, " "), strings.Join(s.Toolsets, " ")
}

// Describe is a short summary for audit entries.
func (s TokenScope) Describe() string {
	sites, projects := "all sites", "all projects"
	if len(s.Sites) > 0 {
		sites = "sites " + strings.Join(s.Sites, ", ")
	}
	if len(s.Projects) > 0 {
		projects = fmt.Sprintf("%d projects", len(s.Projects))
	}
	return fmt.Sprintf("%s, %s, toolsets %s", sites, projects, strings.Join(s.Toolsets, ", "))
}

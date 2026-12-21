package mcp_server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	access_tokens "obzly/internal/features/access_tokens"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A token (or OAuth grant) can be limited to Sites, projects and toolsets.
// Toolsets decide which tools and resources are listed and callable (the
// middleware below); Sites and projects are checked on every Site call the
// executor makes, so no tool, resource or query id reaches past them, and
// lists of sites, projects and monitors are narrowed to them.

// tokenGrant is what the token behind a request may reach.
type tokenGrant struct {
	grantID   uuid.UUID // the personal token, or the OAuth grant (family)
	kind      string
	name      string
	clientID  string
	expiresAt time.Time
	scopes    []string
	sites     []string
	projects  []string
	// allowed: the toolsets the token allows; enabled: those served on this
	// request (narrowed by the toolsets URL parameter).
	allowed   []string
	enabled   []string
	requested []string
}

// grantKey carries the request's *tokenGrant to tools and the executor.
type grantKey struct{}

// scopeError: a call outside the token's scope. The agent can fix it (another
// project or site, or a new token), so the message says how.
type scopeError struct{ message string }

// scopeInstructions follow the server instructions.
const scopeInstructions = ` A token may be limited to some sites, projects and toolsets: call whoami to see which,
with your limits. Tools outside its toolsets are not listed, and calls outside its sites or projects are refused.`

const (
	grantExtraKey = "grant"
	// toolsetsParam on the /mcp URL narrows a request to core plus these toolsets.
	toolsetsParam = "toolsets"
)

// projectFreeSiteCalls name no project: identity, the project list (narrowed
// in the response) and an asset, whose project is checked in the response.
var projectFreeSiteCalls = &callAllowlist{}

func init() {
	projectFreeSiteCalls.add(http.MethodGet, "/projects", "/users/me", "/inventory/assets/{asset}")
}

func (e *scopeError) Error() string { return e.message }

// newTokenGrant reads the token's scope and the request's toolsets parameter
// (comma-separated, or repeated). An unknown toolset name is an error.
func newTokenGrant(token *access_tokens.AccessToken, r *http.Request) (*tokenGrant, error) {
	scope := token.Scope()
	grant := &tokenGrant{
		grantID: token.GrantID(), kind: token.Kind, name: token.Name, expiresAt: token.ExpiresAt,
		scopes: strings.Fields(token.Scopes), sites: scope.Sites, projects: scope.Projects,
		allowed: access_tokens.ExpandToolsets(scope.Toolsets),
	}
	if token.ClientID != nil {
		grant.clientID = *token.ClientID
	}
	grant.enabled = grant.allowed

	var requested []string
	for _, value := range r.URL.Query()[toolsetsParam] {
		for name := range strings.SplitSeq(value, ",") {
			if name = strings.TrimSpace(name); name != "" && !slices.Contains(requested, name) {
				requested = append(requested, name)
			}
		}
	}
	if len(requested) == 0 {
		return grant, nil
	}
	for _, name := range requested {
		if name != access_tokens.ToolsetAll && !access_tokens.IsToolset(name) {
			return nil, fmt.Errorf("unknown toolset %q in the %s parameter - known: %s, or all", name,
				toolsetsParam, strings.Join(access_tokens.AllToolsets(), ", "))
		}
	}
	grant.requested = requested
	if !slices.Contains(requested, access_tokens.ToolsetAll) {
		grant.enabled = slices.DeleteFunc(slices.Clone(grant.allowed), func(name string) bool {
			return name != access_tokens.ToolsetCore && !slices.Contains(requested, name)
		})
	}
	return grant, nil
}

// grantFromInfo is the grant verifyToken stored, or nil (tests, old callers):
// nil means no limits.
func grantFromInfo(info *auth.TokenInfo) *tokenGrant {
	if info == nil {
		return nil
	}
	grant, _ := info.Extra[grantExtraKey].(*tokenGrant)
	return grant
}

func grantFrom(ctx context.Context) *tokenGrant {
	grant, _ := ctx.Value(grantKey{}).(*tokenGrant)
	return grant
}

// scopeMiddleware hides the tools and resources of toolsets the request
// doesn't enable, refuses calls to them, and hands the grant to the tool.
func scopeMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		var grant *tokenGrant
		if extra := req.GetExtra(); extra != nil {
			grant = grantFromInfo(extra.TokenInfo)
		}
		if grant == nil {
			return next(ctx, method, req)
		}
		ctx = context.WithValue(ctx, grantKey{}, grant)

		switch typed := req.(type) {
		case *mcp.CallToolRequest:
			if toolset := toolsetOfTool(typed.Params.Name); !grant.enables(toolset) {
				return grant.refuseTool(typed, toolset), nil
			}
		case *mcp.ReadResourceRequest:
			if toolset := toolsetOfResourceURI(typed.Params.URI); !grant.enables(toolset) {
				return nil, fmt.Errorf("%s needs the %s toolset, which %s", typed.Params.URI, toolset,
					grant.toolsetNote(toolset))
			}
		}

		result, err := next(ctx, method, req)
		if err != nil {
			return result, err
		}
		switch typed := result.(type) {
		case *mcp.ListToolsResult:
			typed.Tools = slices.DeleteFunc(slices.Clone(typed.Tools), func(tool *mcp.Tool) bool {
				return !grant.enables(toolsetOfTool(tool.Name))
			})
		case *mcp.ListResourcesResult:
			typed.Resources = slices.DeleteFunc(slices.Clone(typed.Resources), func(r *mcp.Resource) bool {
				return !grant.enables(toolsetOfResource(r.Name))
			})
		case *mcp.ListResourceTemplatesResult:
			typed.ResourceTemplates = slices.DeleteFunc(slices.Clone(typed.ResourceTemplates),
				func(r *mcp.ResourceTemplate) bool { return !grant.enables(toolsetOfResource(r.Name)) })
		}
		return result, nil
	}
}

// checkCallScope refuses a Site call outside the token's sites or projects:
// the site (on a control plane), a {project} path segment, a projectId query
// parameter or body field. A call naming no project is refused for a
// project-limited token unless the response is narrowed instead.
func checkCallScope(
	ctx context.Context, controlPlane bool, site, method, path string, query url.Values, body any,
) error {
	grant := grantFrom(ctx)
	if grant == nil {
		return nil
	}
	if controlPlane && len(grant.sites) > 0 && !slices.Contains(grant.sites, site) {
		return &scopeError{fmt.Sprintf("site %q is outside this token's scope - it may use %s (see whoami)",
			site, strings.Join(grant.sites, ", "))}
	}
	if len(grant.projects) == 0 {
		return nil
	}

	projects := projectsOfCall(method, path, query, body)
	for _, project := range projects {
		if !grant.allowsProject(project) {
			return &scopeError{fmt.Sprintf("project %s is outside this token's scope - list_projects shows the "+
				"projects it may use", project)}
		}
	}
	if len(projects) == 0 && !projectFreeSiteCalls.matches(method, path) {
		return &scopeError{"this token is limited to some projects: name one with the project argument " +
			"(list_projects shows them)"}
	}
	return nil
}

// scopedResponse narrows (or checks) a response of a project-limited or
// site-limited token; nil when the call's response needs nothing.
func scopedResponse(ctx context.Context, central bool, method, path string) func(json.RawMessage) (any, error) {
	grant := grantFrom(ctx)
	if grant == nil || method != http.MethodGet || (len(grant.sites) == 0 && len(grant.projects) == 0) {
		return nil
	}
	switch {
	case central && path == "/control-plane/sites" && len(grant.sites) > 0:
		return func(raw json.RawMessage) (any, error) {
			return filterItems(raw, "", func(item map[string]any) bool {
				id, _ := item["id"].(string)
				return slices.Contains(grant.sites, id)
			})
		}
	case central && path == "/synthetics/checks":
		return func(raw json.RawMessage) (any, error) {
			return filterItems(raw, "", func(item map[string]any) bool {
				destination, _ := item["destination"].(map[string]any)
				site, _ := destination["siteId"].(string)
				project, _ := destination["projectId"].(string)
				return (len(grant.sites) == 0 || slices.Contains(grant.sites, site)) &&
					(len(grant.projects) == 0 || grant.allowsProject(project))
			})
		}
	case !central && path == "/projects" && len(grant.projects) > 0:
		return func(raw json.RawMessage) (any, error) {
			return filterItems(raw, "projects", func(item map[string]any) bool {
				id, _ := item["id"].(string)
				return grant.allowsProject(id)
			})
		}
	case !central && len(grant.projects) > 0 && strings.HasPrefix(path, "/inventory/assets/"):
		return func(raw json.RawMessage) (any, error) {
			var response struct {
				Asset struct {
					ProjectID string `json:"projectId"`
				} `json:"asset"`
			}
			if err := json.Unmarshal(raw, &response); err != nil {
				return nil, fmt.Errorf("failed to decode response: %w", err)
			}
			if !grant.allowsProject(response.Asset.ProjectID) {
				return nil, &scopeError{"this asset belongs to a project outside this token's scope"}
			}
			return raw, nil
		}
	}
	return nil
}

// limited: the token reaches only some sites or projects (nil: no token limits).
func (g *tokenGrant) limited() bool {
	return g != nil && (len(g.sites) > 0 || len(g.projects) > 0)
}

func (g *tokenGrant) enables(toolset string) bool {
	return slices.Contains(g.enabled, toolset)
}

func (g *tokenGrant) allowsProject(project string) bool {
	id, err := uuid.Parse(strings.TrimSpace(project))
	return err == nil && slices.Contains(g.projects, id.String())
}

// toolsetNote says why a toolset is off and how to turn it on.
func (g *tokenGrant) toolsetNote(toolset string) string {
	if slices.Contains(g.allowed, toolset) {
		return fmt.Sprintf("this connection left out (add %s to the %s parameter of the /mcp URL, or drop "+
			"the parameter)", toolset, toolsetsParam)
	}
	return "this token doesn't have - the user can add it to the token under Profile, AI assistant access"
}

func (g *tokenGrant) refuseTool(request *mcp.CallToolRequest, toolset string) *mcp.CallToolResult {
	name := request.Params.Name
	err := &scopeError{fmt.Sprintf("%s is in the %s toolset, which %s", name, toolset, g.toolsetNote(toolset))}
	// Rate limited like any call, so refused calls can't flood the audit log.
	if user := userFrom(request); user != nil {
		tokenID, _ := request.Extra.TokenInfo.Extra[tokenIDExtraKey].(uuid.UUID)
		if limitErr := checkRateLimits(user.ID, tokenID); limitErr != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: limitErr.Error()}}}
		}
		auditToolCall("tool", name, user.ID, request.Extra.TokenInfo, request.Params.Arguments, 0, err,
			callMeta{client: clientName(request.Session)})
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
}

// projectsOfCall is every project a call names: in its path (a {project}
// segment of a matching allowlist pattern), its query or its body.
func projectsOfCall(method, path string, query url.Values, body any) []string {
	var projects []string
	for _, list := range []*callAllowlist{siteCallAllowlist, siteWriteAllowlist} {
		projects = append(projects, list.projectSegments(method, path)...)
	}
	if project := query.Get("projectId"); project != "" {
		projects = append(projects, project)
	}
	if fields := argumentFields(body); fields != nil {
		if project, ok := fields["projectId"].(string); ok && project != "" {
			projects = append(projects, project)
		}
	}
	return projects
}

// projectSegments is the {project} segment of every pattern path matches.
func (a *callAllowlist) projectSegments(method, path string) []string {
	decoded, err := url.PathUnescape(path)
	if err != nil {
		return nil
	}
	segments := strings.Split(strings.Trim(decoded, "/"), "/")
	a.mu.RLock()
	defer a.mu.RUnlock()
	var projects []string
	for _, pattern := range a.patterns[method] {
		if !matchSegments(pattern, segments) {
			continue
		}
		if i := slices.Index(pattern, "{project}"); i >= 0 {
			projects = append(projects, segments[i])
		}
	}
	return projects
}

// filterItems keeps the items of a JSON list (top level, or under key) that keep returns true for.
func filterItems(raw json.RawMessage, key string, keep func(map[string]any) bool) (any, error) {
	var items []map[string]any
	var object map[string]any
	if key == "" {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, fmt.Errorf("failed to decode response: %w", err)
		}
	} else {
		if err := json.Unmarshal(raw, &object); err != nil {
			return nil, fmt.Errorf("failed to decode response: %w", err)
		}
		encoded, _ := json.Marshal(object[key])
		_ = json.Unmarshal(encoded, &items)
	}
	kept := slices.DeleteFunc(items, func(item map[string]any) bool { return !keep(item) })
	if kept == nil {
		kept = []map[string]any{}
	}
	if key == "" {
		return kept, nil
	}
	object[key] = kept
	return object, nil
}

// decodeScoped runs a scopedResponse filter and decodes its result into out.
func decodeScoped(raw json.RawMessage, filter func(json.RawMessage) (any, error), out any) error {
	filtered, err := filter(raw)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	if err := json.Unmarshal(encoded, out); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	return nil
}

// isScopeError reports a refusal by the token's scope (audited as refused).
func isScopeError(err error) bool {
	var scoped *scopeError
	return errors.As(err, &scoped)
}

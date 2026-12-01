package mcp_server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"obzly/internal/config"
	access_tokens "obzly/internal/features/access_tokens"
	logs_querying "obzly/internal/features/logs/querying"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	users_models "obzly/internal/features/users/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type whoamiArgs struct {
	Site string `json:"site,omitempty" jsonschema:"Optional site id from list_sites: also report your role there"`
}

func init() {
	toolMetas["whoami"] = toolMeta{"Who am I", output(jsonSchema{
		"user": objectOf("You", jsonSchema{
			"id": text(""), "name": text(""), "email": text(""), "role": text(""),
		}),
		"token":         anyValue("The token or connected app: kind, name, id, clientId, expiresAt, scopes"),
		"scope":         anyValue("Sites and projects it may use (\"all\" or ids), and its toolsets"),
		"writes":        anyValue("Whether write tools are on for this connection, and why not"),
		"limits":        anyValue("Rate, time, window, row and query job limits that apply"),
		"server":        anyValue("Server version and whether it is a multi-site control plane"),
		"siteRole":      text("Your role on the site asked for (or on this server)"),
		"siteRoleError": text("Why siteRole couldn't be read"),
	})}
}

func (t *toolSet) registerWhoami(server *mcp.Server, add func(name, description string) *mcp.Tool) {
	mcp.AddTool(server, add("whoami",
		"Who you are and what this connection may do: your user and role, the token's sites, projects and "+
			"toolsets, its expiry, whether writes are on, the rate, window, row and query job limits, and the "+
			"server version. Call it first when unsure what you can reach."),
		wrap("whoami", t.whoami))
}

func (t *toolSet) whoami(ctx context.Context, user *users_models.User, args whoamiArgs) (any, error) {
	env := config.GetEnv()
	result := map[string]any{
		"user": map[string]any{"id": user.ID, "name": user.Name, "email": user.Email, "role": user.Role},
		"limits": map[string]any{
			"toolCallsPerSecond": rateLimitPerSecond, "burstPerUser": rateLimitBurst,
			"burstPerToken": tokenRateLimitBurst, "toolTimeoutSeconds": int(toolTimeout.Seconds()),
			"maxResultBytes": maxResultBytes, "maxRowsPerCall": maxRows,
			"windowDays": map[string]int{
				"logs": days(maxLogWindow), "traces": days(maxTraceWindow), "metrics": days(maxMetricWindow),
			},
			"logQueriesAtOnce": logs_querying.MaxConcurrentQueries(),
			"queryJobs": map[string]any{
				"runningPerUser": env.QueryJobsPerUser, "resultMinutes": env.QueryJobResultTTLMinutes,
				"maxRowsKept": logs_queryjobs.MaxRows, "timeoutSeconds": env.QueryJobTimeoutSeconds,
			},
			"writesPerWindow": writeLimitPerWindow, "writeWindowMinutes": int(writeLimitWindow.Minutes()),
		},
	}
	serverInfo := map[string]any{"version": t.version, "controlPlane": t.exec.controlPlane}
	if t.exec.controlPlane {
		serverInfo["note"] = "query job limits are this server's; each Site applies its own"
	}
	result["server"] = serverInfo

	grant := grantFrom(ctx)
	writesOn := grant != nil && access_tokens.WriteEnabled() &&
		access_tokens.HasScope(grant.scopes, access_tokens.ScopeMCPWrite) && grant.enables(access_tokens.ToolsetWrite)
	writes := map[string]any{"enabled": writesOn}
	switch {
	case writesOn:
	case !access_tokens.WriteEnabled():
		writes["reason"] = "write tools are turned off on this server (MCP_WRITE_ENABLED)"
	case grant == nil || !access_tokens.HasScope(grant.scopes, access_tokens.ScopeMCPWrite):
		writes["reason"] = "this token was created read-only"
	default:
		writes["reason"] = "the write toolset is not on for this connection"
	}
	result["writes"] = writes

	if grant != nil {
		kind := "personal access token"
		if grant.kind == access_tokens.KindOAuth {
			kind = "connected app (OAuth)"
		}
		token := map[string]any{
			"kind": kind, "name": grant.name, "id": grant.grantID, "expiresAt": grant.expiresAt.Format(time.RFC3339),
			"scopes": grant.scopes,
		}
		if grant.clientID != "" {
			token["clientId"] = grant.clientID
		}
		result["token"] = token
		scope := map[string]any{
			"sites": allOr(grant.sites), "projects": allOr(grant.projects), "toolsets": grant.enabled,
			"allowedToolsets": grant.allowed,
		}
		if len(grant.requested) > 0 {
			scope["requestedToolsets"] = grant.requested
		}
		if off := slices.DeleteFunc(slices.Clone(grant.allowed), grant.enables); len(off) > 0 {
			scope["note"] = "allowed toolsets left out by this connection's toolsets parameter: " +
				strings.Join(off, ", ")
		}
		result["scope"] = scope
	}

	if args.Site != "" || !t.exec.controlPlane {
		var me struct {
			Role string `json:"role"`
		}
		if err := t.exec.siteCall(ctx, user, args.Site, http.MethodGet, "/users/me", nil, nil, &me); err != nil {
			result["siteRoleError"] = err.Error()
		} else {
			result["siteRole"] = me.Role
		}
	}
	return result, nil
}

func allOr(values []string) any {
	if len(values) == 0 {
		return "all"
	}
	return values
}

func days(d time.Duration) int {
	return int(d.Hours() / 24)
}

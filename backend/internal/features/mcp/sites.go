package mcp_server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/singleflight"
)

// On a control plane a call without a site was always an error, though many
// tokens can use one site only: that one is filled in before the tool runs, so
// query ids, cursors and links carry it. With several, the error lists them.
// Never for a write tool, or where site is an optional filter (rememberTool).

const (
	usableSitesTTL     = time.Minute
	usableSitesTimeout = 10 * time.Second
	maxSiteEntries     = 10_000
	maxSitesNamed      = 20
)

// siteListKey: sites is the token's site limit, so a changed one is read anew.
type siteListKey struct {
	user, token uuid.UUID
	sites       string
}

type siteListEntry struct {
	ids     []string
	expires time.Time
}

type siteListCache struct {
	mu      sync.Mutex
	entries map[siteListKey]siteListEntry
	now     func() time.Time
	lookups singleflight.Group
}

var usableSites = &siteListCache{entries: map[siteListKey]siteListEntry{}, now: time.Now}

func (t *toolSet) siteMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if request, ok := req.(*mcp.CallToolRequest); ok && t.exec.controlPlane {
			if err := t.fillInSite(ctx, request); err != nil {
				return errorResult(err), nil
			}
		}
		return next(ctx, method, req)
	}
}

// fillInSite only fails for a call over the rate limits, which come before
// the lookup so a refused call can't cause one.
func (t *toolSet) fillInSite(ctx context.Context, request *mcp.CallToolRequest) error {
	call := callFrom(ctx)
	tool, _ := toolArgumentsOf(request.Params.Name)
	if call == nil || call.user == nil || !tool.needsSite {
		return nil
	}
	fields := map[string]json.RawMessage{}
	if raw := request.Params.Arguments; len(raw) > 0 && json.Unmarshal(raw, &fields) != nil {
		return nil // the SDK says what is wrong with them
	}
	if site, given := fields["site"]; given && string(site) != `""` {
		return nil
	}
	if err := call.limit(); err != nil {
		return err
	}
	sites := t.sitesOf(ctx, call)
	if len(sites) != 1 {
		call.siteChoices = sites
		return nil
	}
	if fields == nil { // arguments were null
		fields = map[string]json.RawMessage{}
	}
	fields["site"], _ = json.Marshal(sites[0])
	filled, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	request.Params.Arguments, call.pickedSite = filled, sites[0]
	return nil
}

// sitesOf is the ids of the sites the call's token may use; none when they
// can't be read. That is kept too, so a failing lookup isn't repeated by every
// call. Each call is still authorized by the proxy and the token's scope.
// Parallel calls share one lookup, which goes on when one of them ends.
func (t *toolSet) sitesOf(ctx context.Context, call *mcpCall) []string {
	key := siteListKey{user: call.user.ID, token: call.tokenID()}
	if grant := grantFrom(ctx); grant != nil {
		key.sites = strings.Join(grant.sites, ",")
	}
	if ids, ok := usableSites.get(key); ok {
		return ids
	}
	found := usableSites.lookups.DoChan(fmt.Sprint(key), func() (any, error) {
		if ids, ok := usableSites.get(key); ok { // a lookup that just ended
			return ids, nil
		}
		ids, _ := guarded("list usable sites", func() ([]string, error) {
			return t.lookUpSites(context.WithoutCancel(ctx), call)
		})
		usableSites.put(key, ids)
		return ids, nil
	})
	select {
	case result := <-found:
		ids, _ := result.Val.([]string)
		return ids
	case <-ctx.Done():
		return nil
	}
}

func (t *toolSet) lookUpSites(ctx context.Context, call *mcpCall) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, usableSitesTimeout)
	defer cancel()
	if satisfied, _ := call.info.Extra[mfaExtraKey].(bool); satisfied {
		ctx = context.WithValue(ctx, tokenMFAKey{}, true)
	}
	var sites []struct {
		ID string `json:"id"`
	}
	if err := t.exec.centralCall(ctx, call.user, http.MethodGet, "/control-plane/sites", nil, &sites); err != nil {
		return nil, err
	}
	var ids []string
	for _, site := range sites {
		ids = append(ids, site.ID)
	}
	return ids, nil
}

// missingSiteError names the sites to choose from when the lookup found several.
func missingSiteError(ctx context.Context) error {
	message := `"site" is required on this server - call list_sites to see the ones you can use`
	if call := callFrom(ctx); call != nil && len(call.siteChoices) > 0 {
		named := call.siteChoices[:min(len(call.siteChoices), maxSitesNamed)]
		message = `"site" is required on this server - pass one of ` + strings.Join(named, ", ")
		if more := len(call.siteChoices) - len(named); more > 0 {
			message += fmt.Sprintf(" or %d more", more)
		}
		message += " (list_sites describes them)"
	}
	return &callError{kind: kindMissingSite, message: message}
}

// addNotes says in a result how the call was read: the site filled in, and what
// parseSearch noted about the query.
func (c *mcpCall) addNotes(output any) any {
	result, ok := output.(map[string]any)
	if !ok || result == nil {
		return output
	}
	var notes []string
	if existing, _ := result["note"].(string); existing != "" {
		notes = append(notes, existing)
	}
	if c.queryNote != "" {
		notes = append(notes, c.queryNote)
	}
	if c.pickedSite != "" {
		notes = append(notes, fmt.Sprintf("site was not given: read %s, the only one you can use.", c.pickedSite))
	}
	if len(notes) > 0 {
		result["note"] = strings.Join(notes, " ")
	}
	return result
}

func (c *siteListCache) get(key siteListKey) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || c.now().After(entry.expires) {
		delete(c.entries, key)
		return nil, false
	}
	return entry.ids, true
}

func (c *siteListCache) put(key siteListKey, ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.entries) >= maxSiteEntries {
		for old, entry := range c.entries {
			if now.After(entry.expires) {
				delete(c.entries, old)
			}
		}
		if len(c.entries) >= maxSiteEntries {
			clear(c.entries)
		}
	}
	c.entries[key] = siteListEntry{ids, now.Add(usableSitesTTL)}
}

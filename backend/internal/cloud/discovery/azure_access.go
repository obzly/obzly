package discovery

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"obzly/internal/synthetics/spec"
)

const (
	azurePermissionsAPIVersion = "2022-04-01"
	azureReaderRole            = "Reader role"
	azureReaderMissing         = "Reader role missing"
)

var errAzureReaderMissing = errors.New("the subscription's resources aren't all readable")

// azurePermissions are the roles the identity has on a scope, inherited ones included.
type azurePermissions struct {
	Value []struct {
		Actions    []string `json:"actions"`
		NotActions []string `json:"notActions"`
	} `json:"value"`
}

// reads reports whether some role lets the identity read every resource of this type.
func (p azurePermissions) reads(resourceType string) bool {
	action := resourceType + "/read"
	matches := func(pattern string) bool { return azureActionMatches(pattern, action) }
	for _, role := range p.Value {
		if slices.ContainsFunc(role.Actions, matches) && !slices.ContainsFunc(role.NotActions, matches) {
			return true
		}
	}
	return false
}

// azureActionMatches: a * stands for any text, slashes included, and case doesn't matter.
func azureActionMatches(pattern, action string) bool {
	parts := strings.Split(strings.ToLower(pattern), "*")
	action = strings.ToLower(action)
	if len(parts) == 1 {
		return action == parts[0]
	}
	first, last := parts[0], parts[len(parts)-1]
	if !strings.HasPrefix(action, first) {
		return false
	}
	action = action[len(first):]
	for _, part := range parts[1 : len(parts)-1] {
		at := strings.Index(action, part)
		if at < 0 {
			return false
		}
		action = action[at+len(part):]
	}
	return strings.HasSuffix(action, last)
}

// azureUnread is what the identity can't be shown to read in a subscription, and why.
type azureUnread struct {
	err   error
	types []string
}

// azureUnreadable are the subscriptions of wanted (resource types each) where what isn't found may
// still be there: Resource Graph leaves out what the identity can't read without an error. The error
// is errAzureReaderMissing where a type isn't readable, another one where that couldn't be told.
// Seeing the subscription, or something in it, proves nothing: Cost Management Reader and Security
// Reader see some of it too.
func azureUnreadable(
	ctx context.Context, options Options, token string, wanted map[string][]string,
) map[string]azureUnread {
	unreadable := map[string]azureUnread{}
	var mu sync.Mutex
	inParallel(slices.Sorted(maps.Keys(wanted)), maxRegionsInParallel, func(subscription string) {
		var permissions azurePermissions
		status, err := azureJSON(ctx, options.HTTP, http.MethodGet, orDefault(options.AzureManagement, azureManagement)+
			"/subscriptions/"+url.PathEscape(subscription)+"/providers/Microsoft.Authorization/permissions?api-version="+
			azurePermissionsAPIVersion, token, nil, &permissions)
		unread := azureUnread{err: err, types: wanted[subscription]}
		if status == http.StatusForbidden || status == http.StatusUnauthorized {
			unread.err = errAzureReaderMissing
		}
		if err == nil {
			unread.err = errAzureReaderMissing
			unread.types = slices.DeleteFunc(slices.Clone(unread.types), permissions.reads)
		}
		if len(unread.types) == 0 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		unreadable[subscription] = unread
	})
	return unreadable
}

// azureEach asks for the same resource types in every subscription.
func azureEach(subscriptions, types []string) map[string][]string {
	wanted := make(map[string][]string, len(subscriptions))
	for _, subscription := range subscriptions {
		wanted[subscription] = types
	}
	return wanted
}

// azureSubscriptions are the ones the connection covers that the identity can see; false when they
// couldn't be listed. A management group without any is one it can't read.
func azureSubscriptions(
	ctx context.Context, connection spec.CloudConnection, options Options, token string, t *tracker,
) ([]string, bool) {
	if connection.Scope != "management_group" {
		return []string{strings.ToLower(connection.ScopeID)}, true
	}
	rows, ok := azureGraph[azureSubscriptionRow](ctx, connection, options, token, azureSubscriptionsQuery,
		maxAzureResources, t)
	if !ok {
		return nil, false
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.SubscriptionID)
	}
	if len(ids) == 0 {
		t.azureAccess(errAzureReaderMissing)
	}
	return ids, true
}

// azureAccess notes err of azureUnreadable on the use.
func (t *tracker) azureAccess(err error) {
	if errors.Is(err, errAzureReaderMissing) {
		t.call(azureReaderRole, err, true)
		return
	}
	t.call("Microsoft.Authorization/permissions/read", err, false)
}

// azureAccessAdvice is a section's state and reason for err of azureUnreadable.
func azureAccessAdvice(err error) (string, string) {
	if errors.Is(err, errAzureReaderMissing) {
		return spec.AdviceNeedsPermission, azureReaderRole
	}
	return spec.AdviceError, "couldn't read the identity's own permissions: " + err.Error()
}

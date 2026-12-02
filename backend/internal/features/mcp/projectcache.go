package mcp_server

import (
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// A project given by name cost a whole project list per call (through the
// proxy on a control plane), and an agent repeats the same name on every call.
// The id is only a lookup: each call is still authorized by the Site, so a
// stale entry can't widen access, only miss a rename for projectNameTTL.

const (
	projectNameTTL        = 30 * time.Second
	maxProjectNameEntries = 10_000
)

type projectNameKey struct {
	user       uuid.UUID
	site, name string
}

type projectNameEntry struct {
	id      string
	expires time.Time
}

type projectNameCache struct {
	mu      sync.Mutex
	entries map[projectNameKey]projectNameEntry
	now     func() time.Time
}

var projectNames = &projectNameCache{entries: map[projectNameKey]projectNameEntry{}, now: time.Now}

func (c *projectNameCache) get(user uuid.UUID, site, name string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := projectNameKey{user, site, strings.ToLower(name)}
	entry, ok := c.entries[key]
	if !ok || c.now().After(entry.expires) {
		delete(c.entries, key)
		return "", false
	}
	return entry.id, true
}

func (c *projectNameCache) put(user uuid.UUID, site, name, id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.entries) >= maxProjectNameEntries {
		for key, entry := range c.entries {
			if now.After(entry.expires) {
				delete(c.entries, key)
			}
		}
		if len(c.entries) >= maxProjectNameEntries {
			clear(c.entries)
		}
	}
	c.entries[projectNameKey{user, site, strings.ToLower(name)}] = projectNameEntry{id, now.Add(projectNameTTL)}
}

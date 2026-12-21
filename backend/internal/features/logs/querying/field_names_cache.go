package logs_querying

import (
	"context"
	"sync"
	"time"

	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
)

// fieldNamesTTL: the field picker asks on every keystroke, and each answer
// read the project's newest segments; its attribute names change slowly.
const fieldNamesTTL = 30 * time.Second

// fieldNames is this replica's recent discoveries per project.
var fieldNames = &fieldNamesCache{entries: map[uuid.UUID]cachedFieldNames{}}

type fieldNamesCache struct {
	mu      sync.Mutex
	entries map[uuid.UUID]cachedFieldNames
}

type cachedFieldNames struct {
	names []string
	at    time.Time
}

// get answers from a discovery younger than fieldNamesTTL, else discovers.
// Failures and empty answers (a project whose first logs are still on their
// way) aren't kept.
func (c *fieldNamesCache) get(ctx context.Context, projectID uuid.UUID) ([]string, error) {
	now := time.Now().UTC()
	c.mu.Lock()
	entry, ok := c.entries[projectID]
	c.mu.Unlock()
	if ok && now.Sub(entry.at) < fieldNamesTTL {
		return entry.names, nil
	}

	names, err := logs_core.GetLogCoreRepository().DiscoverFields(ctx, projectID)
	if err != nil || len(names) == 0 {
		return names, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, cached := range c.entries {
		if now.Sub(cached.at) >= fieldNamesTTL {
			delete(c.entries, id)
		}
	}
	c.entries[projectID] = cachedFieldNames{names, now}
	return names, nil
}

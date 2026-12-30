package rum_apps

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/storage"
	"obzly/internal/util/logger"
	"obzly/internal/util/recovery"
)

const (
	// refreshInterval plus refreshTimeout stay under the 10 s a change may
	// take to reach every replica.
	refreshInterval = 5 * time.Second
	refreshTimeout  = 4 * time.Second
)

// registry is every active web app by key, so a stranger's request never costs
// a database query.
type registry struct {
	byKey atomic.Pointer[map[string]*rum_core.App]
	// mu orders refreshes: an older read must not replace a newer one.
	mu sync.Mutex
}

var active = &registry{}

// ActiveByKey is the enabled web app with this public key, from memory. The
// app is shared: don't change it.
func ActiveByKey(key string) (*rum_core.App, bool) {
	apps := active.byKey.Load()
	if apps == nil {
		return nil, false
	}
	app, ok := (*apps)[key]
	return app, ok
}

// Loaded is false until the first list was read. Until then a key that isn't
// found may still be a real one.
func Loaded() bool { return active.byKey.Load() != nil }

// ActiveApps is every enabled web app, from memory.
func ActiveApps() []rum_core.App {
	apps := active.byKey.Load()
	if apps == nil {
		return []rum_core.App{}
	}
	list := make([]rum_core.App, 0, len(*apps))
	for _, app := range *apps {
		list = append(list, *app)
	}
	return list
}

// StartRefresh loads the active web apps, then keeps them current until ctx
// ends. While Postgres can't be read the last list stays in use.
func StartRefresh(ctx context.Context) {
	refreshLogged(ctx)
	go func() {
		ticker := time.NewTicker(refreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refreshLogged(ctx)
			}
		}
	}()
}

// Refresh reads the active web apps now.
func Refresh(ctx context.Context) error { return active.refresh(ctx) }

func (r *registry) refresh(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	var apps []*rum_core.App
	if err := storage.GetDb().WithContext(ctx).Where("enabled").Find(&apps).Error; err != nil {
		return err
	}
	byKey := make(map[string]*rum_core.App, len(apps))
	for _, app := range apps {
		byKey[app.PublicKey] = app
	}
	r.byKey.Store(&byKey)
	return nil
}

func refreshLogged(ctx context.Context) {
	defer recovery.Log(logger.GetLogger(), "rum-apps")
	if err := Refresh(ctx); err != nil && ctx.Err() == nil {
		logger.GetLogger().Warn("Failed to refresh the RUM web apps; using the last list, if any", "error", err)
	}
}

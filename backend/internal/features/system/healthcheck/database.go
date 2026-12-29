package system_healthcheck

import (
	"context"
	"errors"
	"sync"
	"time"

	"gorm.io/gorm"
)

const (
	databaseCheckTimeout = time.Second
	// databaseCheckTTL: anyone can call the endpoint, so its calls share an answer.
	databaseCheckTTL = 3 * time.Second
)

var errDatabaseUnavailable = errors.New("the database does not answer")

// databaseCheck asks Postgres for an answer, one question at a time.
type databaseCheck struct {
	getDb func() *gorm.DB

	mu        sync.Mutex
	checkedAt time.Time
	err       error
}

// check holds the lock while it asks: calls that arrive meanwhile wait at most
// databaseCheckTimeout and then share the answer.
func (c *databaseCheck) check() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.checkedAt.IsZero() && time.Since(c.checkedAt) < databaseCheckTTL {
		return c.err
	}

	// Not the caller's context: one that hangs up must not fail the others.
	ctx, cancel := context.WithTimeout(context.Background(), databaseCheckTimeout)
	defer cancel()
	c.err = nil
	// Exec, because a gorm Raw without Scan never sends anything.
	if err := c.getDb().WithContext(ctx).Exec("SELECT 1").Error; err != nil {
		c.err = errDatabaseUnavailable
	}
	c.checkedAt = time.Now().UTC()
	return c.err
}

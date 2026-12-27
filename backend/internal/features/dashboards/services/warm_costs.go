package dashboards_services

import (
	"context"
	"encoding/json"
	"time"

	"github.com/valkey-io/valkey-go"
)

const (
	warmCostPrefix = "dashboard_warm_cost:v1:"
	// warmFailureKept is longer than sharedWarmRetry, so a panel tried again
	// after that still counts its earlier failures.
	warmFailureKept = 2 * sharedWarmRetry
	// warmCostKept: a good run renews its panel's cost every pass. One that
	// didn't fit lately is tried again after this, as its last run may have
	// been slow for once (cold segments).
	warmCostKept = time.Hour
)

// warmCost is what Warmer knows of a panel from its earlier runs.
type warmCost struct {
	// Took is its last good run (0: none yet), or with AtLeast how far it got
	// before a pass ended.
	Took    time.Duration `json:"took"`
	AtLeast bool          `json:"atLeast"`
	// Failures in a row since then, failed or cut off, and when it may run
	// again after them.
	Failures int       `json:"failures"`
	RetryAt  time.Time `json:"retryAt"`
}

// warmCosts remembers what panels cost by their id.
type warmCosts interface {
	// Get returns the known costs; an unreachable store knows none.
	Get(ctx context.Context, ids []string) map[string]warmCost
	Keep(ctx context.Context, id string, cost warmCost)
}

// valkeyWarmCosts shares the costs between replicas: a pass runs on any of
// them, and each would otherwise try every slow panel for itself.
type valkeyWarmCosts struct {
	client valkey.Client
}

func (c valkeyWarmCosts) Get(ctx context.Context, ids []string) map[string]warmCost {
	costs := make(map[string]warmCost, len(ids))
	if len(ids) == 0 {
		return costs
	}
	commands := make(valkey.Commands, len(ids))
	for i, id := range ids {
		commands[i] = c.client.B().Get().Key(warmCostPrefix + id).Build()
	}
	for i, result := range c.client.DoMulti(ctx, commands...) {
		var cost warmCost
		if err := result.DecodeJSON(&cost); err == nil {
			costs[ids[i]] = cost
		}
	}
	return costs
}

func (c valkeyWarmCosts) Keep(ctx context.Context, id string, cost warmCost) {
	encoded, err := json.Marshal(cost)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	c.client.Do(ctx, c.client.B().Set().Key(warmCostPrefix+id).Value(string(encoded)).Px(cost.keptFor(now)).Build())
}

// keptFor is how long c is worth knowing. One that failed after good runs
// goes warmCostKept after its retry is due: in a full pass it finds no room,
// and must get its place back as a new one.
func (c warmCost) keptFor(now time.Time) time.Duration {
	switch {
	case c.Failures == 0:
		return warmCostKept
	case c.Took > 0 && !c.AtLeast:
		return max(c.RetryAt.Sub(now), 0) + warmCostKept
	default:
		return warmFailureKept
	}
}

// failed is c after one more failure at now: left out for sharedWarmRetryFirst,
// twice as long after each further one, up to sharedWarmRetry.
func (c warmCost) failed(now time.Time) warmCost {
	wait := sharedWarmRetryFirst
	for range c.Failures {
		if wait *= 2; wait >= sharedWarmRetry {
			wait = sharedWarmRetry
			break
		}
	}
	return warmCost{Took: c.Took, AtLeast: c.AtLeast, Failures: c.Failures + 1, RetryAt: now.Add(wait)}
}

// turn orders panels in a pass: the ones that ran well first (the quickest
// of them leading, one failure forgiven), then new ones, then the ones that
// keep failing, so what is known to fit isn't held up by a try.
func (c warmCost) turn() int {
	switch {
	case c.Failures == 0 && c.Took == 0:
		return 1
	case c.Failures == 0 || c.Failures == 1 && c.Took > 0 && !c.AtLeast:
		return 0
	default:
		return 2
	}
}

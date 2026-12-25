package rum_receiving

import (
	"net/netip"
	"time"

	logs_receiving "obzly/internal/features/logs/receiving"
	"obzly/internal/features/orgplan"
	rum_core "obzly/internal/features/rum/core"
	rum_usage "obzly/internal/features/rum/usage"
	"obzly/internal/util/rate_limit"

	"github.com/google/uuid"
)

// limits are how many events are taken: a web app's own while its rate limits
// are on, the Site's while they are off, and the organization's plan always.
type limits struct {
	usage *rum_usage.Counter
	// apps and plan are shared by the replicas. plan is a budget beside that of
	// the project's logs, so visitors can't use up theirs.
	apps *rate_limit.RateLimiter
	plan *rate_limit.RateLimiter
	// addressRate and addressDay hold one address to a share of a web app's events.
	addressRate *rate_limit.KeyedLimiter[sender]
	addressDay  *rate_limit.KeyedLimiter[sender]
	// site is one bucket for all web apps with their rate limits off, siteApps
	// what one of them may take of it.
	site     *rate_limit.KeyedLimiter[struct{}]
	siteApps *rate_limit.KeyedLimiter[uuid.UUID]
}

// sender is an address as one web app sees it. Without a valid address it has no
// share of its own: the control plane counts the visitors it relays.
type sender struct {
	app     uuid.UUID
	address netip.Prefix
}

func newLimits(usage *rum_usage.Counter, name string) *limits {
	return &limits{
		usage: usage,
		apps:  rate_limit.NewNamedRateLimiter(name),
		plan:  rate_limit.NewNamedRateLimiter(name + ":plan"),
		addressRate: rate_limit.NewKeyedLimiter[sender](
			rum_core.AddressEventsPerSecond, rum_core.AddressEventsBurst, rum_core.MaxAddresses),
		addressDay: rate_limit.NewKeyedLimiter[sender](
			rum_core.AddressEventsPerSecond, rum_core.AddressEventsBurst, rum_core.MaxAddresses),
		site: rate_limit.NewKeyedLimiter[struct{}](rum_core.SiteEventsPerSecond, rum_core.SiteEventsBurst, 1),
		siteApps: rate_limit.NewKeyedLimiter[uuid.UUID](
			rum_core.SiteAppEventsPerSecond, rum_core.SiteAppEventsBurst, rum_core.MaxAddresses),
	}
}

// refuses tells from memory whether take would refuse n events of from anyway,
// so that they aren't read or converted first.
func (l *limits) refuses(app *rum_core.App, from sender, n int, now time.Time) (outcome, bool) {
	if app.RateLimitsEnabled {
		if l.usage.Reached(app.ID, app.DailyLimit) {
			return overDaily.after(untilMidnight(now)), true
		}
		if wait := l.addressWait(app, from); wait > 0 {
			return overAddress.after(wait), true
		}
		if refused, wait := l.apps.Refuses(app.ID, n, rum_core.AppEventsPerSecond, rum_core.AppEventsBurst); refused {
			return overRate.after(wait), true
		}
	} else if wait := l.siteWait(app); wait > 0 {
		return overSite.after(wait), true
	}
	if limit := orgplan.Current().LogsPerSecondLimit; limit > 0 {
		refused, wait := l.plan.Refuses(app.ProjectID, n, limit, limit*logs_receiving.LogsBurstMultiplier)
		if refused {
			return overSite.after(wait), true
		}
	}
	return accepted, false
}

// take takes n events from the limits that apply to app. The Site's comes last:
// what the plan refuses must not use up the other projects' share.
func (l *limits) take(app *rum_core.App, n int) (outcome, bool) {
	if app.RateLimitsEnabled {
		decision := l.apps.TakeBatch(app.ID, n, rum_core.AppEventsPerSecond, rum_core.AppEventsBurst)
		if !decision.Allowed {
			return overRate.after(decision.RetryAfter), false
		}
	}
	if limit := orgplan.Current().LogsPerSecondLimit; limit > 0 {
		decision := l.plan.TakeBatch(app.ProjectID, n, limit, limit*logs_receiving.LogsBurstMultiplier)
		if !decision.Allowed {
			return overSite.after(decision.RetryAfter), false
		}
	}
	if !app.RateLimitsEnabled {
		// Both are asked before either is charged. Requests at the same moment may
		// all pass, but the buckets then owe what they took.
		if wait := l.siteWait(app); wait > 0 {
			return overSite.after(wait), false
		}
		l.siteApps.Debit(app.ID, n, rum_core.SiteAppEventsPerSecond, rum_core.SiteAppEventsBurst)
		l.site.Debit(struct{}{}, n, rum_core.SiteEventsPerSecond, rum_core.SiteEventsBurst)
	}
	return accepted, true
}

// siteWait is how long until a web app without rate limits may send again.
func (l *limits) siteWait(app *rum_core.App) time.Duration {
	return max(
		l.siteApps.Wait(app.ID, rum_core.SiteAppEventsPerSecond, rum_core.SiteAppEventsBurst),
		l.site.Wait(struct{}{}, rum_core.SiteEventsPerSecond, rum_core.SiteEventsBurst))
}

// count adds n accepted events, bytes as encoded rows, to what app used and
// returns what they take from an address's shares: from's, if it has any.
func (l *limits) count(app *rum_core.App, from sender, n, bytes int) (cost int) {
	l.usage.Accepted(app.ID, n)
	l.usage.AcceptedBytes(app.ID, bytes)
	cost = rum_core.AddressCost(n, bytes)
	if !app.RateLimitsEnabled || !from.address.IsValid() {
		return cost
	}
	l.addressRate.Debit(from, cost, rum_core.AddressEventsPerSecond, rum_core.AddressEventsBurst)
	perSecond, burst := rum_core.AddressDailyShare(app.DailyLimit)
	l.addressDay.Debit(from, cost, perSecond, burst)
	return cost
}

func (l *limits) addressWait(app *rum_core.App, from sender) time.Duration {
	if !from.address.IsValid() {
		return 0
	}
	perSecond, burst := rum_core.AddressDailyShare(app.DailyLimit)
	return max(
		l.addressRate.Wait(from, rum_core.AddressEventsPerSecond, rum_core.AddressEventsBurst),
		l.addressDay.Wait(from, perSecond, burst))
}

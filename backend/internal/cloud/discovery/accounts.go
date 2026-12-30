package discovery

import (
	"context"
	"slices"

	"obzly/internal/synthetics/spec"
)

// coveredAccounts is what a scan learned about the accounts and regions its connection covers, so
// the Site can tell one that is gone from one that couldn't be read.
type coveredAccounts struct {
	ids []string
	// all: ids is every account, listed without a failure or a limit.
	all bool
	// regions of the accounts whose regions are known for sure.
	regions map[string][]string
}

// listed notes the accounts of the connection; all when none is missing.
func (t *tracker) listed(ids []string, all bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.accounts.ids, t.accounts.all = slices.Clone(ids), all
}

// listedAccounts are the accounts the scan was to read, also those it couldn't sign in to.
func (t *tracker) listedAccounts() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.accounts.ids)
}

// cloudAccounts is every account the connection covers, or nil when that isn't known for sure.
func (t *tracker) cloudAccounts() []spec.CloudAccount {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.accounts.all {
		return nil
	}
	accounts := make([]spec.CloudAccount, 0, len(t.accounts.ids))
	for _, id := range t.accounts.ids {
		regions := slices.Clone(t.accounts.regions[id])
		slices.Sort(regions)
		accounts = append(accounts, spec.CloudAccount{ID: id, Regions: regions})
	}
	return accounts
}

// awsAccountRegions are the regions to read in an account: the connection's own, or all enabled
// ones. False when they couldn't be listed.
func awsAccountRegions(
	ctx context.Context, connection spec.CloudConnection, account awsAccount, t *tracker,
) ([]string, bool) {
	regions := connection.Regions
	if len(regions) == 0 {
		sub := newTracker()
		regions = awsEnabledRegions(ctx, account, sub)
		t.merge(sub)
		if sub.failedAny("ec2:DescribeRegions") {
			return regions, false
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.accounts.regions == nil {
		t.accounts.regions = map[string][]string{}
	}
	t.accounts.regions[account.id] = regions
	return regions, true
}

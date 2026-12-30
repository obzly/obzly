package discovery

import (
	"context"
	"maps"
	"slices"
	"strings"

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
// ones, apart from those the Organization blocks. False when they couldn't be listed.
func awsAccountRegions(
	ctx context.Context, connection spec.CloudConnection, account awsAccount, t *tracker,
) (regions, blocked []string, ok bool) {
	listed := connection.Regions
	if len(listed) == 0 {
		if listed, ok = awsEnabledRegions(ctx, account, t); !ok {
			return listed, nil, false
		}
	}
	regions, blocked = awsOpenRegions(ctx, account, listed, t)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.accounts.regions == nil {
		t.accounts.regions = map[string][]string{}
	}
	// A blocked region isn't gone: what was found there may still exist.
	t.accounts.regions[account.id] = listed
	return regions, blocked, true
}

// block notes regions an Organization's policy blocks.
func (t *tracker) block(regions []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, region := range regions {
		t.blocked[region] = true
	}
}

// blockedNote says which regions were left out because of that; "" when none.
func (t *tracker) blockedNote() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.blocked) == 0 {
		return ""
	}
	return "not read, " + spec.PostureBlockedReason + ": " + strings.Join(slices.Sorted(maps.Keys(t.blocked)), ", ")
}

package spec

import (
	"slices"
	"strings"
)

// CloudAccount is an account or subscription a connection covers. Regions is empty when the refresh
// couldn't tell which ones it has.
type CloudAccount struct {
	ID      string   `json:"id"`
	Regions []string `json:"regions,omitempty"`
}

// StillCovered reports whether a connection covers an account's region. accounts is every account it
// covers; empty is not known, and then nothing counts as gone. Account-wide data has no region.
func StillCovered(accounts []CloudAccount, account, region string) bool {
	if len(accounts) == 0 {
		return true
	}
	for _, each := range accounts {
		if strings.EqualFold(each.ID, account) {
			return len(each.Regions) == 0 || region == "" || region == GlobalRegion ||
				slices.Contains(each.Regions, region)
		}
	}
	return false
}

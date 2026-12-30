package discovery

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"obzly/internal/synthetics/spec"
)

// Cost advice (docs/CLOUD_COST_POSTURE.md "Recommendations"): savings recommendations from the
// providers and Obzly's own checks, existing commitments and the providers' purchase
// recommendations, read weekly by the connection that reads cost.

// AdviceResult is one advice refresh: the batch to send (the reporter splits it), the report,
// and the billing API calls it made (Cost Explorer charges per call).
type AdviceResult struct {
	Batch    spec.AdviceBatch
	Info     spec.AdviceScanInfo
	Requests int
	// Retry is what couldn't be read, to read again at the next cost refresh; nil when all was.
	Retry *AdviceRetry
}

// AdviceRetry names the sections, and the accounts of them, to read again before the weekly refresh.
// Cost Explorer's are left out once a call was made: each is charged.
type AdviceRetry struct {
	Sections []string `json:"sections"`
	// Accounts: empty is all of them.
	Accounts []string `json:"accounts,omitempty"`
	// After: not before this.
	After time.Time `json:"after,omitzero"`
}

const (
	// adviceMaxPerRegion bounds one region's recommendations and checked volumes.
	adviceMaxPerRegion = 2000
	daysPerMonth       = 30.4375
	hoursPerMonth      = 730
	// awsPublicIPv4Hourly: AWS charges every public IPv4 address $0.005 an hour, in use or not.
	awsPublicIPv4MonthlyMicros = 3_650_000
	// gp3 costs 20% less per GiB-month than gp2 at the same baseline performance.
	gp3SavingsShare = 0.2
	// adviceSignInFailed: every member of a project sees section reasons, so
	// they leave out the provider's error; the scan's report has it.
	adviceSignInFailed = "couldn't sign in: an admin can see why in the cloud connection's cost status"
)

// sectionRank orders section states: a worse state from any account or region wins, so a
// section is ok only when every part of it was read.
var sectionRank = map[string]int{
	spec.AdviceOK: 0, spec.AdviceNotEnabled: 1, spec.AdviceNeedsPermission: 2, spec.AdviceError: 3,
}

// adviceCollector gathers what accounts and regions read in parallel find.
type adviceCollector struct {
	mu          sync.Mutex
	recs        []spec.CostRecommendation
	commitments []spec.Commitment
	coverage    []spec.CommitmentCoverage
	options     []spec.PurchaseOption
	sections    map[string]spec.AdviceSection
	requests    int
	// only: what a retry reads; nil is everything.
	only     *AdviceRetry
	read     []spec.AdviceRead
	accounts []spec.CloudAccount
	// unread accounts of a section that isn't ok; everyAccount when it isn't known which.
	unread       map[string]bool
	everyAccount bool
}

var adviceSections = []string{spec.AdviceRightsizing, spec.AdviceChecks, spec.AdviceCommitments, spec.AdvicePlanner}

// CollectAdvice reads the connection's recommendations, commitments and purchase options once.
func CollectAdvice(ctx context.Context, connection spec.CloudConnection, options Options, now time.Time) AdviceResult {
	return collectAdvice(ctx, connection, options, nil, now)
}

// RetryAdvice reads again only what an earlier refresh couldn't read.
func RetryAdvice(
	ctx context.Context, connection spec.CloudConnection, options Options, retry AdviceRetry, now time.Time,
) AdviceResult {
	return collectAdvice(ctx, connection, options, &retry, now)
}

func collectAdvice(
	ctx context.Context, connection spec.CloudConnection, options Options, only *AdviceRetry, now time.Time,
) AdviceResult {
	options = options.prepared()
	c := &adviceCollector{sections: map[string]spec.AdviceSection{}, only: only, unread: map[string]bool{}}
	switch connection.Provider {
	case spec.ProviderAWS:
		collectAWSAdvice(ctx, connection, options, c)
	case spec.ProviderAzure:
		collectAzureAdvice(ctx, connection, options, c)
	default:
		for _, section := range []string{spec.AdviceRightsizing, spec.AdviceChecks, spec.AdviceCommitments,
			spec.AdvicePlanner} {
			c.section(section, spec.AdviceError, fmt.Sprintf("unknown provider %q", connection.Provider))
		}
	}
	if ctx.Err() != nil {
		c.everyAccount = true
		for section := range c.sections {
			// What was paid for tells itself when a call of it failed.
			if c.charged(section) {
				continue
			}
			c.section(section, spec.AdviceError, "the refresh ran out of time")
		}
	}
	recs := dedupeRecommendations(c.recs)
	sections := make([]spec.AdviceSection, 0, len(c.sections))
	for _, section := range c.sections {
		sections = append(sections, section)
	}
	sort.Slice(sections, func(i, j int) bool { return sections[i].Section < sections[j].Section })
	sort.SliceStable(c.options, func(i, j int) bool { return optionKey(c.options[i]) < optionKey(c.options[j]) })
	result := AdviceResult{
		Batch: spec.AdviceBatch{
			ConnectionID: connection.ID, ConnectionName: connection.Name, Provider: connection.Provider,
			GeneratedAt: now.UTC(), Sections: sections, Recommendations: recs, Commitments: c.commitments,
			Coverage: c.coverage, Options: c.options, Scoped: true, Read: c.read, Accounts: c.accounts,
		},
		Info: spec.AdviceScanInfo{Recommendations: len(recs), Commitments: len(c.commitments),
			Options: len(c.options), Sections: sections},
		Requests: c.requests,
		Retry:    c.retry(),
	}
	if only != nil {
		result.Batch.Sections, result.Batch.Retried, result.Batch.Accounts = nil, sections, nil
	}
	return result
}

// wants reports whether this refresh reads a section: a retry only reads those that failed.
func (c *adviceCollector) wants(section string) bool {
	return c.only == nil || slices.Contains(c.only.Sections, section)
}

// charged reports whether a section's calls were paid for.
func (c *adviceCollector) charged(section string) bool {
	return c.requests > 0 && (section == spec.AdviceCommitments || section == spec.AdvicePlanner)
}

// PaidPartRead reports whether every call that is charged was made and answered.
func (r AdviceResult) PaidPartRead() bool {
	return r.Requests > 0 && !slices.ContainsFunc(r.Info.Sections, func(section spec.AdviceSection) bool {
		return section.State == spec.AdviceError &&
			(section.Section == spec.AdviceCommitments || section.Section == spec.AdvicePlanner)
	})
}

// retry is what to read again before the next weekly refresh.
func (c *adviceCollector) retry() *AdviceRetry {
	retry := &AdviceRetry{}
	for _, name := range adviceSections {
		section, read := c.sections[name]
		if read && section.State != spec.AdviceOK && !c.charged(name) {
			retry.Sections = append(retry.Sections, name)
		}
	}
	if len(retry.Sections) == 0 {
		return nil
	}
	if !c.everyAccount {
		retry.Accounts = slices.Sorted(maps.Keys(c.unread))
	}
	return retry
}

// section records how a part of a section went; ok only where it hasn't gone worse elsewhere.
func (c *adviceCollector) section(name, state, reason string) {
	if !c.wants(name) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	current, seen := c.sections[name]
	if seen && sectionRank[current.State] >= sectionRank[state] {
		return
	}
	c.sections[name] = spec.AdviceSection{Section: name, State: state, Reason: clip(reason, 500)}
}

// failed is section for a part of one account that couldn't be read.
func (c *adviceCollector) failed(account, name, state, reason string) {
	c.section(name, state, reason)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unread[account] = true
}

// readAll notes that a section read an account completely, or only these regions of it.
func (c *adviceCollector) readAll(name, account string, regions []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	slices.Sort(regions)
	c.read = append(c.read, spec.AdviceRead{Section: name, Account: account, Regions: regions})
}

func (c *adviceCollector) addRecs(recs ...spec.CostRecommendation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recs = append(c.recs, recs...)
}

func (c *adviceCollector) addCommitments(commitments ...spec.Commitment) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.commitments = append(c.commitments, commitments...)
}

func (c *adviceCollector) addOption(option spec.PurchaseOption) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.options = append(c.options, option)
}

func (c *adviceCollector) addCoverage(coverage spec.CommitmentCoverage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.coverage = append(c.coverage, coverage)
}

func (c *adviceCollector) request() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
}

// dedupeRecommendations keeps one recommendation per resource and kind, the provider's over
// Obzly's own check (the provider knows the resource's real usage).
func dedupeRecommendations(recs []spec.CostRecommendation) []spec.CostRecommendation {
	best := map[string]int{}
	var out []spec.CostRecommendation
	for _, rec := range recs {
		key := rec.ResourceKey + "\x00" + rec.Kind
		if i, ok := best[key]; ok {
			if out[i].Source == spec.RecommendFromObzly && rec.Source != spec.RecommendFromObzly {
				out[i] = rec
			}
			continue
		}
		best[key] = len(out)
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func optionKey(option spec.PurchaseOption) string {
	return fmt.Sprintf("%s|%s|%s|%03d", option.Type, option.Term, option.Payment, option.LookbackDays)
}

// microsOf converts a provider's decimal amount (a number or numeric text) to millionths.
func microsOf(value float64) int64 { return int64(math.Round(value * 1_000_000)) }

func textMicros(value string) int64 {
	micros, err := parseMicros(strings.TrimSpace(value))
	if err != nil {
		return 0
	}
	return micros
}

// monthlyFrom scales an amount over days to a month.
func monthlyFrom(micros int64, days int) int64 {
	if days <= 0 {
		return 0
	}
	return int64(math.Round(float64(micros) * daysPerMonth / float64(days)))
}

// riskLevel maps a 0-4 performance risk to low, medium or high.
func riskLevel(risk float64) string {
	switch {
	case risk < 1.5:
		return "low"
	case risk < 3:
		return "medium"
	}
	return "high"
}

func clip(text string, limit int) string {
	text = strings.TrimSpace(text)
	if len(text) > limit {
		return text[:limit]
	}
	return text
}

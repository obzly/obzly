package discovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"math/big"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"obzly/internal/synthetics/spec"
)

// Cost reading (docs/CLOUD_COST_POSTURE.md "Cost"): a connection's FOCUS export and its billing
// API, aggregated to daily rows in millionths of the currency, sent to a Site in batches.

// costStateVersion changes when what was read before must be read once more: 2 since v1.3.11, whose
// fixes only reach stored days that are read again.
const costStateVersion = 2

// CostState is what the probe keeps between one connection's cost refreshes, on its Site and on its
// own disk.
type CostState struct {
	Version int `json:"version,omitempty"`
	// Tags are the tracked tags the export was read with.
	Tags []string `json:"tags,omitempty"`
	// Periods: per billing period (YYYY-MM), a fingerprint of the export files last sent.
	Periods map[string]string `json:"periods,omitempty"`
	// ExportFrom and ExportThrough: the first and last day the export had cost for (YYYY-MM-DD).
	ExportFrom    string `json:"exportFrom,omitempty"`
	ExportThrough string `json:"exportThrough,omitempty"`
	// APIBackfilled: the billing API's first, longer read has been sent.
	APIBackfilled bool `json:"apiBackfilled,omitempty"`
	// APIThrough: the last day read from the billing API and sent.
	APIThrough string `json:"apiThrough,omitempty"`
	// APICheckedOn: the day the open months were last read again (once a day).
	APICheckedOn string `json:"apiCheckedOn,omitempty"`
	// ClosedMonth: the last month (YYYY-MM) the provider has closed.
	ClosedMonth string `json:"closedMonth,omitempty"`
	// AdviceAt: when recommendations were last read and sent (weekly).
	AdviceAt time.Time `json:"adviceAt,omitzero"`
	// AdviceRetry: what that refresh couldn't read, to read again with the next cost refresh.
	AdviceRetry *AdviceRetry `json:"adviceRetry,omitempty"`
}

// Prepared is the state to refresh from with these tracked tags, and whether something must be read
// again: everything after a version that read it differently, the export after a change of tags.
func (s CostState) Prepared(trackedTags []string) (CostState, bool) {
	if s.Version != costStateVersion {
		return CostState{Version: costStateVersion, Tags: trackedTags, AdviceAt: s.AdviceAt,
			AdviceRetry: s.AdviceRetry}, true
	}
	s.Periods = maps.Clone(s.Periods)
	if slices.Equal(s.Tags, trackedTags) {
		return s, false
	}
	s.Tags, s.Periods = trackedTags, nil
	return s, true
}

// CostDelivery is one batch to send; once the Site has it, Record notes that in the state.
type CostDelivery struct {
	Batch       spec.CostBatch
	Period      string
	Fingerprint string
	record      func(state *CostState)
}

func (d CostDelivery) Record(state *CostState) {
	if d.record != nil {
		d.record(state)
	}
}

// CostResult is one refresh: what to send, and the report for the control plane.
type CostResult struct {
	Deliveries    []CostDelivery
	ExportThrough string
	Scan          spec.CloudScan
}

const (
	// costAPIBackfillDays: the billing API's first read; later reads redo
	// costAPIRecentDays, and once a day the months the provider hasn't closed.
	costAPIBackfillDays = 90
	costAPIRecentDays   = 5
	// costMaxPeriods: export billing periods read on the first refresh.
	costMaxPeriods = 13
	// costEstimatedDays: the last days of cost the provider hasn't finalised.
	costEstimatedDays = 2
	// monthOpenDays: exports and Azure's API don't say when a month is closed; that is done within the
	// first days of the next one.
	monthOpenDays = 5
	// costMaxFileBytes bounds one export file the probe reads.
	costMaxFileBytes = 2 << 30
	dayLayout        = "2006-01-02"
)

// costFile is one export file: Period is its billing period (YYYY-MM) and Dir the delivery it
// belongs to (a period's newest delivery replaces the older ones).
type costFile struct {
	Key      string
	Dir      string
	Period   string
	Size     int64
	Modified time.Time
	ETag     string
}

// costReader is one provider's access to billing data, signed in.
type costReader interface {
	exportFiles(ctx context.Context, export *spec.CostExport) ([]costFile, error)
	openFile(ctx context.Context, export *spec.CostExport, file costFile) (io.ReadCloser, error)
	// api adds daily cost for from..to (inclusive) to a.
	api(ctx context.Context, from, to time.Time, a *costAggregator) error
	forecast(ctx context.Context, today time.Time) ([]spec.CostForecast, error)
	billingAccount() string
}

// CollectCost reads what changed since state and returns the batches to send. now is the time
// of the refresh (its UTC day is today).
func CollectCost(
	ctx context.Context, connection spec.CloudConnection, state CostState, options Options, now time.Time,
) CostResult {
	started := time.Now().UTC()
	ctx, stats := withStats(ctx)
	options = options.prepared()
	t := newTracker()
	info := &spec.CostScanInfo{}
	result := CostResult{ExportThrough: state.ExportThrough}
	settings := connection.Cost
	switch {
	case settings == nil:
		t.fail(fmt.Errorf("the cost use has no settings"))
	case settings.Scope == spec.CostScopeVia:
		result.Scan = costScan(ctx, started, stats, info,
			spec.UseResult{State: spec.UseOK, Message: "cost is read by another connection"})
		return result
	default:
		reader := newCostReader(ctx, connection, options, t, info)
		if reader != nil {
			result = collectCost(ctx, connection, *settings, state, reader, t, info, now)
		}
	}
	result.Scan = costScan(ctx, started, stats, info, t.result())
	result.Scan.Errors = t.errorList()
	return result
}

// TestCost is Test access for the cost use: sign in, list the export's files, and ask the
// billing API for yesterday.
func TestCost(ctx context.Context, connection spec.CloudConnection, options Options, now time.Time) spec.UseResult {
	ctx, _ = withStats(ctx)
	options = options.prepared()
	t := newTracker()
	info := &spec.CostScanInfo{}
	settings := connection.Cost
	if settings == nil || settings.Scope == spec.CostScopeVia {
		return spec.UseResult{State: spec.UseOK, Message: "cost is read by another connection"}
	}
	reader := newCostReader(ctx, connection, options, t, info)
	if reader == nil {
		return t.result()
	}
	var notes []string
	if settings.Source != spec.CostSourceAPI && settings.Export != nil {
		files, err := reader.exportFiles(ctx, settings.Export)
		switch {
		case err != nil:
		case len(files) == 0:
			notes = append(notes, "the export has no files yet")
		default:
			newest := slices.MaxFunc(files, func(a, b costFile) int { return a.Modified.Compare(b.Modified) })
			notes = append(notes, fmt.Sprintf("export readable, newest file %s (%s)", path.Base(newest.Key),
				newest.Modified.Format(dayLayout)))
		}
	}
	if settings.Source != spec.CostSourceExport {
		day := utcDay(now).AddDate(0, 0, -1)
		aggregator := newCostAggregator(nil, connection.Provider)
		if reader.api(ctx, day, day, aggregator) == nil {
			notes = append(notes, "billing API readable")
		}
	}
	use := t.result()
	if use.State == spec.UseOK && len(notes) > 0 {
		use.Message = strings.Join(notes, "; ")
	}
	return use
}

func newCostReader(
	ctx context.Context, connection spec.CloudConnection, options Options, t *tracker, info *spec.CostScanInfo,
) costReader {
	switch connection.Provider {
	case spec.ProviderAWS:
		return newAWSCostReader(ctx, connection, options, t, info)
	case spec.ProviderAzure:
		return newAzureCostReader(ctx, connection, options, t, info)
	}
	t.fail(fmt.Errorf("unknown provider %q", connection.Provider))
	return nil
}

func collectCost(
	ctx context.Context, connection spec.CloudConnection, settings spec.CostSettings, state CostState,
	reader costReader, t *tracker, info *spec.CostScanInfo, now time.Time,
) CostResult {
	today := utcDay(now)
	result := CostResult{ExportThrough: state.ExportThrough}
	settled := today.AddDate(0, 0, -costEstimatedDays-1).Format(dayLayout)
	exportSettled := settled
	if today.Day() <= monthOpenDays {
		exportSettled = min(settled, thisMonth(today).AddDate(0, -1, -1).Format(dayLayout))
	}
	batch := func(source, from, to, finalThrough string, rows []spec.CostRow) spec.CostBatch {
		info.Rows += len(rows)
		return spec.CostBatch{
			ConnectionID: connection.ID, ConnectionName: connection.Name, Provider: connection.Provider,
			Source: source, From: from, To: to, Rows: rows, FinalThrough: finalThrough,
		}
	}
	exportFrom, clearedFrom := state.ExportFrom, ""
	if settings.Source != spec.CostSourceAPI && settings.Export != nil {
		info.Source = spec.CostSourceExport
		otherAccounts := map[string]bool{}
		for _, period := range exportPeriods(ctx, reader, settings.Export, state, today, info) {
			aggregator := newCostAggregator(settings.TrackedTags, connection.Provider)
			if connection.Provider == spec.ProviderAWS && settings.Scope != spec.CostScopeBilling {
				// A payer's export holds every member account.
				aggregator.onlyAccount, aggregator.otherAccounts = reader.billingAccount(), otherAccounts
			}
			ok := true
			for _, file := range period.files {
				if err := readExportFile(ctx, reader, settings.Export, file, aggregator); err != nil {
					t.call("reading "+path.Base(file.Key), err, false)
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
			start, end := periodBounds(period.name, today)
			from, to := start.Format(dayLayout), end.Format(dayLayout)
			firstDay := aggregator.firstDay(from, to)
			if period.oldest && firstDay != "" {
				// The days before an export's first one are the billing API's.
				from = firstDay
			}
			aggregator.moveInto(from, to, info)
			rows := aggregator.rows(today)
			if len(rows) == 0 && len(otherAccounts) == 0 && state.Periods[period.name] == "" {
				// No cost yet, and none sent before that must go.
				continue
			}
			through := lastDay(rows)
			result.Deliveries = append(result.Deliveries, CostDelivery{
				Batch:  batch(spec.CostSourceExport, from, to, exportSettled, rows),
				Period: period.name, Fingerprint: period.fingerprint,
				record: func(state *CostState) {
					if state.Periods == nil {
						state.Periods = map[string]string{}
					}
					state.Periods[period.name] = period.fingerprint
					state.ExportThrough = max(state.ExportThrough, through)
					state.ExportFrom = earliest(state.ExportFrom, firstDay)
				},
			})
			result.ExportThrough = max(result.ExportThrough, through)
			exportFrom, clearedFrom = earliest(exportFrom, firstDay), earliest(clearedFrom, from)
		}
		info.OtherAccounts = len(otherAccounts)
	}
	if settings.Source != spec.CostSourceExport {
		plan := planAPI(state, connection.Provider, settings.Source == spec.CostSourceAuto, today, exportFrom,
			result.ExportThrough, clearedFrom)
		var deliveries []CostDelivery
		firstEstimated, complete := "", true
		for _, days := range plan.reads {
			aggregator := newCostAggregator(settings.TrackedTags, connection.Provider)
			if err := reader.api(ctx, days.from, days.to, aggregator); err != nil {
				complete = false
				continue
			}
			firstEstimated = earliest(firstEstimated, aggregator.estimatedFrom)
			rows := aggregator.rows(today)
			from, to := days.from.Format(dayLayout), days.to.Format(dayLayout)
			deliveries = append(deliveries, CostDelivery{
				Batch:  batch(spec.CostSourceAPI, from, to, "", rows),
				record: func(state *CostState) { state.APIThrough = max(state.APIThrough, to) },
			})
			if info.Source == "" || len(rows) > 0 {
				info.Source = spec.CostSourceAPI
			}
			info.From, info.To = earliest(info.From, from), max(info.To, to)
		}
		if complete && plan.openMonths && len(deliveries) > 0 {
			final, closed := plan.settle(connection.Provider, today, firstEstimated, settled)
			info.FinalThrough = final
			for i := range deliveries {
				deliveries[i].Batch.FinalThrough = final
			}
			last := &deliveries[len(deliveries)-1]
			through := last.record
			last.record = func(state *CostState) {
				through(state)
				state.APIBackfilled, state.APICheckedOn = true, today.Format(dayLayout)
				state.ClosedMonth = max(state.ClosedMonth, closed)
			}
		}
		result.Deliveries = append(result.Deliveries, deliveries...)
	}
	forecast, err := reader.forecast(ctx, today)
	if err == nil && len(forecast) > 0 {
		if len(result.Deliveries) == 0 {
			// Nothing changed: a batch with no days only updates the forecast.
			source := info.Source
			if source == "" {
				source = spec.CostSourceAPI
			}
			result.Deliveries = append(result.Deliveries, CostDelivery{Batch: spec.CostBatch{
				ConnectionID: connection.ID, ConnectionName: connection.Name, Provider: connection.Provider,
				Source: source,
			}})
		}
		last := &result.Deliveries[len(result.Deliveries)-1].Batch
		last.Forecast = forecast
	}
	if result.ExportThrough != "" {
		info.FinalThrough = min(result.ExportThrough, exportSettled)
	}
	return result
}

// apiPlan is which days a refresh reads from the billing API. openMonths: they include every day the
// provider may still change.
type apiPlan struct {
	reads      []apiDays
	openMonths bool
}

type apiDays struct{ from, to time.Time }

// planAPI: the billing API covers what the export doesn't, which is everything without one, else the
// days before its first and after its last. The first refresh reads costAPIBackfillDays. Later ones
// go on from the last day that arrived, so an outage leaves no hole, and once a day start at the
// first month still open: taxes, fees and credits are booked on its first day and change until then.
// clearedFrom is the first day this refresh's export batches replace.
func planAPI(
	state CostState, provider string, auto bool, today time.Time, exportFrom, exportThrough, clearedFrom string,
) apiPlan {
	oldest := today.AddDate(0, 0, -costAPIBackfillDays)
	plan := apiPlan{openMonths: !state.APIBackfilled || state.APICheckedOn != today.Format(dayLayout)}
	openSince := oldest
	if state.APIBackfilled {
		openSince = firstOpenDay(state, provider, today)
	}
	exportFirst, hasExport := time.Time{}, false
	if auto {
		exportFirst, hasExport = parseDay(exportFrom)
	}
	if before := exportFirst.AddDate(0, 0, -1); hasExport && plan.openMonths && !openSince.After(before) {
		plan.reads = append(plan.reads, apiDays{latest(openSince, oldest), before})
	}

	if auto && exportThrough >= today.AddDate(0, 0, -1).Format(dayLayout) {
		return plan
	}
	from := today.AddDate(0, 0, -costAPIRecentDays)
	if plan.openMonths && openSince.Before(from) {
		from = openSince
	}
	if arrived, ok := parseDay(max(state.APIThrough, exportThrough)); ok {
		// The last days that arrived weren't complete yet.
		if again := arrived.AddDate(0, 0, -costEstimatedDays); again.Before(from) {
			from = again
		}
	}
	if auto {
		if cleared, ok := parseDay(clearedFrom); ok && cleared.Before(from) {
			from = cleared
		}
		if through, ok := parseDay(exportThrough); ok {
			from = latest(from, through.AddDate(0, 0, 1))
		}
	}
	plan.reads = append(plan.reads, apiDays{latest(from, oldest), today})
	return plan
}

func thisMonth(today time.Time) time.Time {
	return time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// firstOpenDay is the first day of this month, or of the last one while that isn't closed, or of an
// earlier one that wasn't read since it closed (after an outage).
func firstOpenDay(state CostState, provider string, today time.Time) time.Time {
	month := thisMonth(today)
	last := month.AddDate(0, -1, 0)
	if closed, err := time.Parse("2006-01", state.ClosedMonth); err == nil && closed.AddDate(0, 1, 0).Before(last) {
		return closed.AddDate(0, 1, 0)
	}
	if state.ClosedMonth >= last.Format("2006-01") ||
		(provider == spec.ProviderAzure && today.Day() > monthOpenDays) {
		return month
	}
	return last
}

// settle is the last day that won't change and the last month that is closed, from what the provider
// marked as estimated in the open months (AWS) or the calendar (Azure).
func (apiPlan) settle(provider string, today time.Time, firstEstimated, settled string) (final, closed string) {
	month := thisMonth(today)
	if provider == spec.ProviderAzure && today.Day() <= monthOpenDays {
		firstEstimated = month.AddDate(0, -1, 0).Format(dayLayout)
	}
	final = settled
	if first, ok := parseDay(firstEstimated); ok {
		final = min(final, first.AddDate(0, 0, -1).Format(dayLayout))
	}
	if firstEstimated == "" || firstEstimated >= month.Format(dayLayout) {
		closed = month.AddDate(0, -1, 0).Format("2006-01")
	}
	return final, closed
}

func parseDay(value string) (time.Time, bool) {
	day, err := time.Parse(dayLayout, value)
	return day, err == nil
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// earliest is the earlier of two days; "" is no day.
func earliest(a, b string) string {
	if a == "" || (b != "" && b < a) {
		return b
	}
	return a
}

type exportPeriod struct {
	name string
	// oldest: the export has no billing period before it.
	oldest      bool
	files       []costFile
	fingerprint string
}

// exportPeriods are the billing periods whose newest delivery changed since state, newest first:
// up to costMaxPeriods on the first refresh.
func exportPeriods(
	ctx context.Context, reader costReader, export *spec.CostExport, state CostState, today time.Time,
	info *spec.CostScanInfo,
) []exportPeriod {
	files, err := reader.exportFiles(ctx, export)
	if err != nil || len(files) == 0 {
		return nil
	}
	byPeriod := map[string][]costFile{}
	for _, file := range files {
		if file.Period != "" && file.Period <= today.Format("2006-01") {
			byPeriod[file.Period] = append(byPeriod[file.Period], file)
		}
	}
	names := make([]string, 0, len(byPeriod))
	for name := range byPeriod {
		names = append(names, name)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	oldest := names[max(0, len(names)-1):]
	if len(names) > costMaxPeriods {
		names = names[:costMaxPeriods]
	}
	var periods []exportPeriod
	for _, name := range names {
		newest := newestDelivery(byPeriod[name])
		fingerprint := filesFingerprint(newest)
		for _, file := range newest {
			if info.LastFileAt == nil || file.Modified.After(*info.LastFileAt) {
				at := file.Modified
				info.LastFile, info.LastFileAt = file.Key, &at
			}
		}
		if state.Periods[name] == fingerprint {
			continue
		}
		periods = append(periods, exportPeriod{
			name: name, oldest: slices.Contains(oldest, name), files: newest, fingerprint: fingerprint,
		})
	}
	return periods
}

// newestDelivery keeps the files of the directory with the newest file: an export that writes a
// new delivery per run leaves older ones next to it.
func newestDelivery(files []costFile) []costFile {
	newestDir, newestAt := "", time.Time{}
	for _, file := range files {
		if file.Modified.After(newestAt) {
			newestDir, newestAt = file.Dir, file.Modified
		}
	}
	var kept []costFile
	for _, file := range files {
		if file.Dir == newestDir {
			kept = append(kept, file)
		}
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Key < kept[j].Key })
	return kept
}

func filesFingerprint(files []costFile) string {
	digest := sha256.New()
	for _, file := range files {
		_, _ = fmt.Fprintf(digest, "%s|%s|%d|%d;", file.Key, file.ETag, file.Size, file.Modified.Unix())
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func readExportFile(
	ctx context.Context, reader costReader, export *spec.CostExport, file costFile, a *costAggregator,
) error {
	if file.Size > costMaxFileBytes {
		return fmt.Errorf("the file is %d MB, more than the probe reads", file.Size>>20)
	}
	body, err := reader.openFile(ctx, export, file)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	return parseFocus(ctx, body, file.Key, a)
}

// periodBounds is a billing period's first and last day, the last at most today.
func periodBounds(period string, today time.Time) (time.Time, time.Time) {
	from, err := time.Parse("2006-01", period)
	if err != nil {
		return today, today
	}
	to := from.AddDate(0, 1, -1)
	if to.After(today) {
		to = today
	}
	return from, to
}

func lastDay(rows []spec.CostRow) string {
	last := ""
	for _, row := range rows {
		last = max(last, row.Day)
	}
	return last
}

func costScan(
	ctx context.Context, started time.Time, stats *scanStats, info *spec.CostScanInfo, use spec.UseResult,
) spec.CloudScan {
	return spec.CloudScan{
		Kind: spec.ScanCost, Uses: map[string]spec.UseResult{spec.UseCost: use}, StartedAt: started,
		Duration: time.Since(started).Seconds(), Throttled: int(stats.throttled.Load()),
		StoodDown: time.Duration(stats.stoodDown.Load()).Seconds(), Cost: info,
		Partial: ctx.Err() != nil,
	}
}

func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// costRecord is one line of billing data, in FOCUS terms.
type costRecord struct {
	day, billingAccount, subAccount, subAccountName, service, region, resource string
	chargeCategory, pricingCategory, currency                                  string
	billed, effective, list                                                    int64
	tags                                                                       map[string]string
}

type costKey struct {
	day, billingAccount, subAccount, service, region, resource, chargeCategory, pricingCategory, currency, tags string
}

type costSums struct {
	billed, effective, list int64
	lines                   int
	subAccountName          string
	tags                    map[string]string
}

// costAggregator sums records by day and dimensions, keeping only the tracked tags.
type costAggregator struct {
	tracked  []string
	provider string
	sums     map[costKey]*costSums
	// onlyAccount leaves out other accounts' lines (AWS), noting them in otherAccounts.
	onlyAccount   string
	otherAccounts map[string]bool
	// estimatedFrom: the first day the provider still calls estimated.
	estimatedFrom string
}

func newCostAggregator(tracked []string, provider string) *costAggregator {
	return &costAggregator{tracked: tracked, provider: provider, sums: map[costKey]*costSums{}}
}

func (a *costAggregator) add(r costRecord) {
	if r.day == "" || r.currency == "" {
		return
	}
	if a.onlyAccount != "" && firstNonEmpty(r.subAccount, r.billingAccount, a.onlyAccount) != a.onlyAccount {
		if r.subAccount != "" {
			a.otherAccounts[r.subAccount] = true
		}
		return
	}
	if a.provider == spec.ProviderAzure {
		// Azure IDs are case-insensitive; inventory and findings use them lowercased.
		r.resource, r.subAccount = strings.ToLower(r.resource), strings.ToLower(r.subAccount)
	}
	var kept map[string]string
	var tagKey strings.Builder
	for _, name := range a.tracked {
		if value, ok := lookupTag(r.tags, name); ok && value != "" {
			if kept == nil {
				kept = map[string]string{}
			}
			kept[name] = value
			fmt.Fprintf(&tagKey, "%s=%s\x00", name, value)
		}
	}
	key := costKey{
		day: r.day, billingAccount: r.billingAccount, subAccount: r.subAccount, service: r.service, region: r.region,
		resource: r.resource, chargeCategory: r.chargeCategory, pricingCategory: r.pricingCategory,
		currency: strings.ToUpper(r.currency), tags: tagKey.String(),
	}
	sums, ok := a.sums[key]
	if !ok {
		sums = &costSums{tags: kept}
		a.sums[key] = sums
	}
	sums.billed += r.billed
	sums.effective += r.effective
	sums.list += r.list
	sums.lines++
	if sums.subAccountName == "" {
		sums.subAccountName = r.subAccountName
	}
}

// firstDay is the first day from..to with cost, "" without one.
func (a *costAggregator) firstDay(from, to string) string {
	first := ""
	for key := range a.sums {
		if key.day >= from && key.day <= to {
			first = earliest(first, key.day)
		}
	}
	return first
}

// moveInto books lines dated outside from..to on the nearest day inside: a bill can hold late usage
// or a fee of another month, and a batch only replaces its own days. info says how much.
func (a *costAggregator) moveInto(from, to string, info *spec.CostScanInfo) {
	var outside []costKey
	for key := range a.sums {
		if key.day < from || key.day > to {
			outside = append(outside, key)
		}
	}
	for _, key := range outside {
		moved := a.sums[key]
		delete(a.sums, key)
		info.MovedLines += moved.lines
		if info.MovedMicros == nil {
			info.MovedMicros = map[string]int64{}
		}
		info.MovedMicros[key.currency] += moved.billed
		key.day = min(max(key.day, from), to)
		sums, ok := a.sums[key]
		if !ok {
			a.sums[key] = moved
			continue
		}
		sums.billed += moved.billed
		sums.effective += moved.effective
		sums.list += moved.list
		sums.lines += moved.lines
	}
}

// rows are the sums as cost rows; the last costEstimatedDays before today are estimated.
func (a *costAggregator) rows(today time.Time) []spec.CostRow {
	estimatedFrom := today.AddDate(0, 0, -costEstimatedDays).Format(dayLayout)
	rows := make([]spec.CostRow, 0, len(a.sums))
	for key, sums := range a.sums {
		if sums.billed == 0 && sums.effective == 0 && sums.list == 0 {
			continue
		}
		rows = append(rows, spec.CostRow{
			Day: key.day, BillingAccount: key.billingAccount, SubAccount: key.subAccount,
			SubAccountName: sums.subAccountName, Service: key.service, Region: key.region, Resource: key.resource,
			ChargeCategory: key.chargeCategory, PricingCategory: key.pricingCategory, Currency: key.currency,
			BilledMicros: sums.billed, EffectiveMicros: sums.effective, ListMicros: sums.list, Tags: sums.tags,
			Estimated: key.day >= estimatedFrom,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Day < rows[j].Day })
	return rows
}

// lookupTag finds a tag case-insensitively (Azure keeps the case it was given; FOCUS tag keys from
// AWS can carry a user: prefix).
func lookupTag(tags map[string]string, name string) (string, bool) {
	if value, ok := tags[name]; ok {
		return value, true
	}
	for key, value := range tags {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(key, "user:"), "user_")
		if strings.EqualFold(key, name) || strings.EqualFold(trimmed, name) {
			return value, true
		}
	}
	return "", false
}

// parseMicros reads a decimal amount ("12.3456789", "-0.5", "1.2E-7") as millionths, rounded half
// away from zero, without going through a float.
func parseMicros(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	if micros, ok := plainMicros(value); ok {
		return micros, nil
	}
	rat, ok := new(big.Rat).SetString(value)
	if !ok {
		return 0, fmt.Errorf("%q isn't an amount", value)
	}
	rat.Mul(rat, big.NewRat(1_000_000, 1))
	num, den := rat.Num(), rat.Denom()
	quotient, remainder := new(big.Int).QuoRem(num, den, new(big.Int))
	if new(big.Int).Mul(new(big.Int).Abs(remainder), big.NewInt(2)).Cmp(den) >= 0 {
		if num.Sign() < 0 {
			quotient.Sub(quotient, big.NewInt(1))
		} else {
			quotient.Add(quotient, big.NewInt(1))
		}
	}
	if !quotient.IsInt64() {
		return 0, fmt.Errorf("%q is too large", value)
	}
	return quotient.Int64(), nil
}

// plainMicros is parseMicros for the common [-]digits[.digits] form.
func plainMicros(value string) (int64, bool) {
	negative := strings.HasPrefix(value, "-")
	value = strings.TrimPrefix(strings.TrimPrefix(value, "-"), "+")
	whole, fraction, _ := strings.Cut(value, ".")
	if whole == "" && fraction == "" || len(whole) > 12 {
		return 0, false
	}
	var micros int64
	for _, c := range whole {
		if c < '0' || c > '9' {
			return 0, false
		}
		micros = micros*10 + int64(c-'0')
	}
	for i := range 6 {
		micros *= 10
		if i < len(fraction) {
			c := fraction[i]
			if c < '0' || c > '9' {
				return 0, false
			}
			micros += int64(c - '0')
		}
	}
	for _, c := range fraction[min(6, len(fraction)):] {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	if len(fraction) > 6 && fraction[6] >= '5' {
		micros++
	}
	if negative {
		micros = -micros
	}
	return micros, true
}

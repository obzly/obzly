package webanalytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"obzly/internal/authz"
	logs_core "obzly/internal/features/logs/core"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/util/geoip"
	"obzly/internal/util/logger"
	"obzly/internal/util/sketch"

	"github.com/google/uuid"
)

const (
	// shortRange: ranges under this are read entirely from raw logs.
	shortRange = 2 * time.Hour
	maxRange   = 400 * 24 * time.Hour
	// maxLiveClosedHours: closed hours not yet built that a report reads
	// from raw logs (beyond that they show as "not summarised yet").
	maxLiveClosedHours = 3
	// panelRows: rows each top list returns.
	panelRows = 50
	// previousCoverage: the share of the previous period's hours that must
	// be summarised for Previous; otherwise it is nil.
	previousCoverage = 0.9
	// comparedCoverage: the share of the range's closed hours that must have
	// a counterpart for Comparison. Under previousCoverage, as the hours at a
	// long range's ends can be known only as part of a day.
	comparedCoverage = 0.8
	// rangeSlack: a viewer's clock can be this far from the server's before
	// "the last 24 hours" counts as longer.
	rangeSlack = 30 * time.Minute
	// sourceListWindow: sources not seen for this long leave the picker.
	sourceListWindow = 30 * 24 * time.Hour
	liveScanTimeout  = time.Minute
	// liveScanBudget bounds a report's whole raw read (every slice, under
	// the UI's 30 s request timeout); what doesn't fit is left out and the
	// report says its live part is partial.
	liveScanBudget = 20 * time.Second
	// liveScanSlice: a live read's closed hours go an hour at a time (or the
	// project's remembered split), newest first, so the current hour comes
	// first when the budget runs out; the current hour goes in liveOpenSlice.
	liveScanSlice   = time.Hour
	dbipAttribution = "IP geolocation by DB-IP"
	// openedNoteEvery: how often opening the report is recorded.
	openedNoteEvery   = 10 * time.Minute
	openedNoteTimeout = 2 * time.Second
)

var (
	ErrForbidden       = errors.New("you can't read this project")
	ErrManageForbidden = errors.New("only project admins can change Web analytics settings")
	ErrInvalidRange    = errors.New("invalid time range: from must be before to, at most 400 days")
)

// ValidationError is a settings change the service refuses.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

type auditWriter interface {
	WriteAuditLog(message string, userID *uuid.UUID, projectID *uuid.UUID)
}

// Service answers the Web analytics page.
type Service struct {
	repo  *repository
	logs  func() logs_core.LogRepository
	geo   *geoip.CountryDB
	audit auditWriter
	now   func() time.Time
	live  *liveCache
	// splits is the builder's remembered split per project (shared through
	// Valkey), where a live read's closed hours start.
	splits  *splitMemory
	slices  *sliceCache
	retries *hourRetries
	// opened is when this process last recorded each project's opening.
	opened *sync.Map
}

// ReportParams: zero From/To mean the last 24 hours; empty Sources all.
type ReportParams struct {
	From    time.Time
	To      time.Time
	Sources []string
	Host    string
}

// rangePlan is which part of a range comes from where.
type rangePlan struct {
	short    bool
	bucket   time.Duration
	from, to time.Time
	// end is where the range's data ends: to, or a little later (see endOf).
	end      time.Time
	liveFrom time.Time
	// closedTo is the end of the range's last whole hour.
	closedTo     time.Time
	liveBucket   time.Duration
	keysFrom     time.Time
	totals       bucketSelection
	keys         bucketSelection
	previous     bucketSelection
	previousFrom time.Time
	hasPrevious  bool
	rollupHours  int
	rollupFrom   *time.Time
	rollupTo     *time.Time
	lastBuiltAt  *time.Time
	missing      int
	// compared is what the changes compare (nil: too little is known).
	compared *comparedHours
	// sized: the slice recent built hours suggest (0: whole hours; see
	// liveSliceFor).
	sized time.Duration
}

// comparedHours are whole hours of a range and the same hours of the period
// before, shift earlier. Only hours known on both sides are in, so a missing
// one never looks like a change.
type comparedHours struct {
	from, to time.Time
	shift    time.Duration
	hours    int
	// complete: every closed hour of the range is in.
	complete          bool
	current, previous bucketSelection
	// live are the current side's hours read from raw logs.
	live map[time.Time]bool
}

// sourceView resolves merges: canonical is what a raw source counts as.
type sourceView struct {
	byKey     map[string]*Source
	canonical map[string]string
	children  map[string][]string
}

// Report builds the Web analytics report for a range. The first report of
// a project creates its settings, which starts its hourly rollups; they go
// on while someone opens it at least every openedWindow.
func (s *Service) Report(ctx context.Context, user *users_models.User, projectID uuid.UUID, params ReportParams,
) (*ReportDTO, error) {
	if err := s.authorize(user, projectID, authz.ProjectRead, ErrForbidden); err != nil {
		return nil, err
	}
	settings, err := s.repo.ensureSettings(ctx, projectID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	summaries := s.noteOpened(ctx, settings, now)
	plan, err := s.plan(ctx, projectID, params, now)
	if err != nil {
		return nil, err
	}

	liveResult, liveInfo, err := s.liveScan(ctx, settings, plan, now)
	if err != nil {
		return nil, err
	}
	if err := s.repo.upsertSources(ctx, liveSources(projectID, liveResult)); err != nil {
		return nil, err
	}
	live := rekey(liveResult)

	storedSources, err := s.repo.sources(ctx, projectID)
	if err != nil {
		return nil, err
	}
	view := newSourceView(storedSources)
	totalRows, err := s.repo.totals(ctx, projectID, plan.totals, keyFilter{})
	if err != nil {
		return nil, err
	}

	selected, rawSelected := view.selection(params.Sources)
	filter := keyFilter{sources: rawSelected, host: params.Host}
	inFilter := func(src, host string) bool {
		return contains(rawSelected, src) && (params.Host == "" || params.Host == host)
	}

	report := &ReportDTO{
		From: plan.from, To: plan.to, BucketSeconds: int64(plan.bucket / time.Second), Live: liveInfo,
		Selected: selected, IPMode: settings.IPMode, ExcludeBots: settings.ExcludeBots,
		Rollups: RollupInfoDTO{Used: !plan.short, Hours: plan.rollupHours, From: plan.rollupFrom, To: plan.rollupTo,
			LastBuiltAt: plan.lastBuiltAt, Missing: plan.missing},
		Summaries: summaries,
	}

	perSource := map[string]*totalsAgg{}
	hosts := map[string]map[string]int64{}
	overall := newTotals()
	closedHours := newTotals()
	series := map[time.Time]*totalsAgg{}
	previous, comparedBefore := newTotals(), newTotals()
	addTotals := func(src, host string, bucket time.Time, agg *totalsAgg) {
		canonical := view.canonicalOf(src)
		if bucket.Before(plan.from) {
			if plan.short {
				if inFilter(src, host) {
					previous.merge(agg)
					if plan.compared != nil &&
						!bucket.Before(plan.compared.from.Add(-plan.compared.shift).Truncate(plan.bucket)) {
						comparedBefore.merge(agg)
					}
				}
				return
			}
			bucket = plan.from
		}
		mergeInto(perSource, canonical, agg)
		if hosts[canonical] == nil {
			hosts[canonical] = map[string]int64{}
		}
		hosts[canonical][host] += agg.requests
		if inFilter(src, host) {
			overall.merge(agg)
			if bucket.Before(plan.closedTo) {
				closedHours.merge(agg)
			}
			mergeInto(series, bucket.Truncate(plan.bucket), agg)
		}
	}
	for _, row := range totalRows {
		addTotals(row.SourceKey, row.Host, row.BucketStart.UTC(), row.aggregate())
	}
	for key, agg := range live.totals {
		addTotals(key.src, key.host, key.bucket, agg)
	}

	report.Sources = s.sourceDTOs(view, perSource, hosts, now)
	report.Hosts = hostList(hosts, selected, view)
	report.Totals = totalsDTO(overall, view, rawSelected, perSource)
	report.Series = seriesDTO(series, plan)

	if plan.hasPrevious {
		previousRows, err := s.repo.totals(ctx, projectID, plan.previous, filter)
		if err != nil {
			return nil, err
		}
		for _, row := range previousRows {
			previous.merge(row.aggregate())
		}
		dto := totalsDTO(previous, view, rawSelected, perSource)
		report.Previous = &dto
	} else if plan.short {
		dto := totalsDTO(previous, view, rawSelected, perSource)
		report.Previous = &dto
	}
	before, current, err := s.comparedTotals(ctx, projectID, plan, filter, live, inFilter, closedHours, comparedBefore)
	if err != nil {
		return nil, err
	}
	if before != nil {
		report.Comparison = plan.compared.dto(totalsDTO(current, view, rawSelected, perSource),
			totalsDTO(before, view, rawSelected, perSource))
	}

	report.Heatmap, err = s.heatmap(ctx, projectID, filter, live, inFilter, now)
	if err != nil {
		return nil, err
	}
	report.Panels, err = s.panels(ctx, projectID, plan, filter, live, inFilter, overall, totalRows, settings)
	if err != nil {
		return nil, err
	}
	report.Geo = s.geoDTO(settings)
	return report, nil
}

// Settings is the settings drawer's content.
func (s *Service) Settings(ctx context.Context, user *users_models.User, projectID uuid.UUID) (*SettingsDTO, error) {
	if err := s.authorize(user, projectID, authz.ProjectRead, ErrForbidden); err != nil {
		return nil, err
	}
	settings, err := s.repo.ensureSettings(ctx, projectID)
	if err != nil {
		return nil, err
	}
	sources, err := s.repo.sources(ctx, projectID)
	if err != nil {
		return nil, err
	}
	last, err := s.repo.lastBuild(ctx, projectID)
	if err != nil {
		return nil, err
	}
	stats, err := s.repo.storage(ctx, projectID)
	if err != nil {
		return nil, err
	}
	decision, _ := authz.Authorize(ctx, user, authz.ProjectManage, authz.Project(projectID))
	dto := &SettingsDTO{
		IPMode: settings.IPMode, RetentionDays: settings.RetentionDays, LogRetentionDays: logRetentionDays(projectID),
		ExcludeBots: settings.ExcludeBots, StaticExtensions: settings.StaticExtensions, GeoEnabled: settings.GeoEnabled,
		Geo: s.geoDTO(settings), Sources: s.sourceDTOs(newSourceView(sources), nil, nil, s.now()),
		Storage: StorageDTO(stats), Schema: schemaDTO(), CanManage: decision.Allowed,
		BuildDelayMin: int(buildLag() / time.Minute), BuildEnabled: settings.BuildEnabled,
		SummariesUntil: summariesUntil(settings), FailedHours: s.retries.waiting(projectID, s.now()),
	}
	if last != nil {
		dto.Build = &BuildDTO{Hour: last.BucketStart.UTC(), BuiltAt: last.BuiltAt.UTC(), DurationMs: last.DurationMs,
			RowsRead: last.RowsRead}
	}
	return dto, nil
}

// UpdateSettings changes the settings and source names; privacy settings
// apply to hours built afterwards.
func (s *Service) UpdateSettings(ctx context.Context, user *users_models.User, projectID uuid.UUID,
	request *UpdateSettingsDTO) (*SettingsDTO, error) {
	if err := s.authorize(user, projectID, authz.ProjectManage, ErrManageForbidden); err != nil {
		return nil, err
	}
	settings, err := s.repo.ensureSettings(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var changes []string
	if request.IPMode != nil && *request.IPMode != settings.IPMode {
		switch *request.IPMode {
		case ipModeTruncate, ipModeHash, ipModeFull:
		default:
			return nil, &ValidationError{"ipMode must be truncate, hash or full"}
		}
		changes = append(changes, fmt.Sprintf("visitor IPs %s → %s", settings.IPMode, *request.IPMode))
		settings.IPMode = *request.IPMode
	}
	if request.RetentionDays != nil && *request.RetentionDays != settings.RetentionDays {
		if *request.RetentionDays < 0 || *request.RetentionDays > 3650 {
			return nil, &ValidationError{"retentionDays must be between 0 (like the logs) and 3650"}
		}
		changes = append(changes, fmt.Sprintf("rollup retention %s → %s", retentionText(settings.RetentionDays),
			retentionText(*request.RetentionDays)))
		settings.RetentionDays = *request.RetentionDays
	}
	if request.ExcludeBots != nil && *request.ExcludeBots != settings.ExcludeBots {
		changes = append(changes, fmt.Sprintf("leave crawlers out %t → %t", settings.ExcludeBots, *request.ExcludeBots))
		settings.ExcludeBots = *request.ExcludeBots
	}
	if request.StaticExtensions != nil {
		extensions := staticExtensionsText(sanitizeStaticExtensions(*request.StaticExtensions))
		if extensions != settings.StaticExtensions {
			changes = append(changes, "static file extensions")
			settings.StaticExtensions = extensions
		}
	}
	if request.GeoEnabled != nil && *request.GeoEnabled != settings.GeoEnabled {
		changes = append(changes, fmt.Sprintf("country lookup %t → %t", settings.GeoEnabled, *request.GeoEnabled))
		settings.GeoEnabled = *request.GeoEnabled
	}
	if request.BuildEnabled != nil && *request.BuildEnabled != settings.BuildEnabled {
		changes = append(changes, fmt.Sprintf("hourly summaries %t → %t", settings.BuildEnabled, *request.BuildEnabled))
		settings.BuildEnabled = *request.BuildEnabled
	}
	sourceChanges, err := s.updateSources(ctx, projectID, request.Sources)
	if err != nil {
		return nil, err
	}
	if len(changes) > 0 {
		settings.UpdatedAt = s.now()
		if err := s.repo.saveSettings(ctx, settings); err != nil {
			return nil, err
		}
	}
	for _, change := range append(changes, sourceChanges...) {
		s.audit.WriteAuditLog("Web analytics settings changed: "+change, &user.ID, &projectID)
	}
	return s.Settings(ctx, user, projectID)
}

func (s *Service) updateSources(ctx context.Context, projectID uuid.UUID, updates []UpdateSourceDTO) ([]string, error) {
	if len(updates) == 0 {
		return nil, nil
	}
	stored, err := s.repo.sources(ctx, projectID)
	if err != nil {
		return nil, err
	}
	byKey := map[string]*Source{}
	for i := range stored {
		byKey[stored[i].SourceKey] = &stored[i]
	}
	var changed []Source
	var messages []string
	for _, update := range updates {
		source := byKey[update.Key]
		if source == nil {
			return nil, &ValidationError{"unknown source " + update.Key}
		}
		name := strings.TrimSpace(update.Name)
		if len(name) > 120 {
			return nil, &ValidationError{"a source name is at most 120 characters"}
		}
		label := displayName(source)
		if name != source.Name {
			if name == "" {
				messages = append(messages, fmt.Sprintf("source %q back to its default name", label))
			} else {
				messages = append(messages, fmt.Sprintf("source %q renamed to %q", label, name))
			}
			source.Name = name
		}
		current := ""
		if source.MergedInto != nil {
			current = *source.MergedInto
		}
		if update.MergedInto != current {
			if update.MergedInto == "" {
				source.MergedInto = nil
				messages = append(messages, fmt.Sprintf("source %q unmerged", label))
			} else {
				target := byKey[update.MergedInto]
				if target == nil || target.SourceKey == source.SourceKey {
					return nil, &ValidationError{"a source can only be merged into another known source"}
				}
				into := target.SourceKey
				source.MergedInto = &into
				messages = append(messages, fmt.Sprintf("source %q merged into %q", label, displayName(target)))
			}
		}
		if update.CountInTotals != nil && *update.CountInTotals != source.CountInTotals {
			source.CountInTotals = *update.CountInTotals
			messages = append(messages, fmt.Sprintf("source %q counted in totals %t → %t", label, !source.CountInTotals,
				source.CountInTotals))
		}
		changed = append(changed, *source)
	}
	// One level only: a source merged into one that is itself merged
	// would hide where its requests went.
	for _, source := range byKey {
		if source.MergedInto == nil {
			continue
		}
		if target := byKey[*source.MergedInto]; target == nil || target.MergedInto != nil {
			return nil, &ValidationError{"merge into a source that isn't merged itself"}
		}
	}
	if err := s.repo.saveSourceNames(ctx, projectID, changed); err != nil {
		return nil, err
	}
	return messages, nil
}

func (s *Service) authorize(user *users_models.User, projectID uuid.UUID, action authz.Action, denied error) error {
	decision, err := authz.Authorize(context.Background(), user, action, authz.Project(projectID))
	if err != nil || !decision.Allowed {
		return denied
	}
	return nil
}

// noteOpened records, at most every openedNoteEvery, that the report was
// opened, which keeps its hourly rollups going (Builder.Build). An opening
// never turns summaries back on that someone switched off.
func (s *Service) noteOpened(ctx context.Context, settings *Settings, now time.Time) SummariesDTO {
	started := settings.BuildEnabled &&
		(now.Sub(settings.LastOpenedAt) > openedWindow || !settings.CreatedAt.Before(now.Add(-openedNoteTimeout)))
	noted, _ := s.opened.Load(settings.ProjectID)
	last, _ := noted.(time.Time)
	if now.Sub(settings.LastOpenedAt) >= openedNoteEvery && now.Sub(last) >= openedNoteEvery {
		s.opened.Store(settings.ProjectID, now)
		noteCtx, cancel := context.WithTimeout(ctx, openedNoteTimeout)
		defer cancel()
		if err := s.repo.noteOpened(noteCtx, settings.ProjectID, now, now.Add(-openedNoteEvery)); err != nil {
			s.opened.Delete(settings.ProjectID)
			logger.GetLogger().Warn("web analytics couldn't record that a report was opened",
				"projectId", settings.ProjectID, "error", err)
		} else {
			settings.LastOpenedAt = now
		}
	}
	return SummariesDTO{Enabled: settings.BuildEnabled, Until: summariesUntil(settings), Started: started}
}

// summariesUntil is when the project's hours stop being summarised unless
// someone opens the report again (nil: they are switched off).
func summariesUntil(settings *Settings) *time.Time {
	if !settings.BuildEnabled {
		return nil
	}
	until := settings.LastOpenedAt.UTC().Add(openedWindow)
	return &until
}

// comparedTotals are the totals of both sides of plan.compared (nil when
// there is nothing to compare); closedHours are those of the range's closed
// hours, shortBefore a short range's previous side.
func (s *Service) comparedTotals(ctx context.Context, projectID uuid.UUID, plan *rangePlan, filter keyFilter,
	live *rollup, inFilter func(src, host string) bool, closedHours, shortBefore *totalsAgg,
) (before, current *totalsAgg, err error) {
	compared := plan.compared
	// A partial live read may have left out compared hours, not only the open one.
	if compared == nil || live.partial && (plan.short || len(compared.live) > 0) {
		return nil, nil, nil
	}
	if plan.short {
		return shortBefore, closedHours, nil
	}
	sum := func(selection bucketSelection) (*totalsAgg, error) {
		rows, err := s.repo.totals(ctx, projectID, selection, filter)
		if err != nil {
			return nil, err
		}
		total := newTotals()
		for _, row := range rows {
			total.merge(row.aggregate())
		}
		return total, nil
	}
	if before, err = sum(compared.previous); err != nil {
		return nil, nil, err
	}
	if compared.complete {
		return before, closedHours, nil
	}
	if current, err = sum(compared.current); err != nil {
		return nil, nil, err
	}
	for key, agg := range live.totals {
		if compared.live[key.bucket] && inFilter(key.src, key.host) {
			current.merge(agg)
		}
	}
	return before, current, nil
}

func (c *comparedHours) dto(current, previous TotalsDTO) *ComparisonDTO {
	return &ComparisonDTO{From: c.from, To: c.to, PreviousFrom: c.from.Add(-c.shift), PreviousTo: c.to.Add(-c.shift),
		Hours: c.hours, Current: current, Previous: previous}
}

// plan decides which buckets come from rollups, which hours are read live,
// and the previous period for change pills.
func (s *Service) plan(ctx context.Context, projectID uuid.UUID, params ReportParams, now time.Time,
) (*rangePlan, error) {
	from, to := params.From.UTC(), params.To.UTC()
	if to.IsZero() || to.After(now) {
		to = now
	}
	if from.IsZero() {
		from = to.Add(-24 * time.Hour)
	}
	if !from.Before(to) || to.Sub(from) > maxRange {
		return nil, ErrInvalidRange
	}
	end := endOf(to, now)
	length := to.Sub(from)
	if length < shortRange {
		bucket := 5 * time.Minute
		if length <= 20*time.Minute {
			bucket = time.Minute
		}
		from = from.Truncate(bucket)
		length = end.Sub(from)
		plan := &rangePlan{short: true, bucket: bucket, from: from, to: to, end: end, closedTo: end,
			liveFrom: from.Add(-length), liveBucket: bucket, keysFrom: from, previousFrom: from.Add(-length)}
		if end.Equal(now) {
			// The last minutes' logs are still arriving.
			plan.closedTo = end.Truncate(bucket)
		}
		if plan.closedTo.After(from) {
			plan.compared = &comparedHours{from: from, to: plan.closedTo, shift: plan.closedTo.Sub(from)}
		}
		return plan, nil
	}

	plan := &rangePlan{bucket: seriesBucket(length), to: to, end: end, liveBucket: time.Hour}
	liveStart := end.Truncate(time.Hour)
	plan.closedTo = liveStart
	rollupFrom := ceilHour(from)
	if rollupFrom.After(liveStart) {
		rollupFrom = liveStart
	}
	plan.from = rollupFrom
	span := to.Sub(rollupFrom)
	previousFrom := rollupFrom.Add(-span).Truncate(time.Hour)
	shift := periodShift(length)
	buildsFrom := previousFrom
	if from := rollupFrom.Add(-shift); from.Before(buildsFrom) {
		buildsFrom = from
	}
	hourBuilds, err := s.repo.builds(ctx, projectID, granularityHour, buildsFrom, liveStart)
	if err != nil {
		return nil, err
	}
	dayBuilds, err := s.repo.builds(ctx, projectID, granularityDay, buildsFrom.Truncate(24*time.Hour), liveStart)
	if err != nil {
		return nil, err
	}
	covered := func(hour time.Time) bool {
		_, hourBuilt := hourBuilds[hour]
		_, dayBuilt := dayBuilds[hour.Truncate(24*time.Hour)]
		return hourBuilt || dayBuilt
	}

	liveFrom := liveStart
	for k := 1; k <= maxLiveClosedHours; k++ {
		hour := liveStart.Add(-time.Duration(k) * time.Hour)
		if hour.Before(rollupFrom) || covered(hour) {
			break
		}
		liveFrom = hour
	}
	plan.liveFrom, plan.keysFrom = liveFrom, liveFrom
	plan.sized = liveSliceFor(hourBuilds)

	plan.totals, plan.keys, plan.rollupHours, plan.missing = selectBuckets(rollupFrom, liveFrom, hourBuilds, dayBuilds,
		plan.bucket >= 24*time.Hour)
	if days := plan.totals.days; len(days) > 0 {
		// The hours of an old day are gone, so a range that starts or ends in
		// one has the whole day: say so instead of a shorter range.
		if days[0].Before(rollupFrom) {
			plan.from = days[0]
		}
		if end := days[len(days)-1].Add(24 * time.Hour); end.After(liveStart) {
			plan.to, plan.end, plan.liveFrom, plan.keysFrom = end, end, end, end
		}
	}
	for hour, build := range hourBuilds {
		if !hour.Before(rollupFrom) && hour.Before(liveFrom) &&
			(plan.lastBuiltAt == nil || build.BuiltAt.After(*plan.lastBuiltAt)) {
			builtAt := build.BuiltAt.UTC()
			plan.lastBuiltAt = &builtAt
		}
	}
	if plan.rollupHours > 0 {
		start, end := plan.from, plan.liveFrom
		plan.rollupFrom, plan.rollupTo = &start, &end
	}

	previous, _, known, missing := selectBuckets(previousFrom, rollupFrom, hourBuilds, dayBuilds, true)
	if known > 0 && float64(known) >= previousCoverage*float64(known+missing) &&
		previous.within(previousFrom, rollupFrom) {
		plan.previous, plan.hasPrevious = previous, true
	}
	plan.previousFrom = previousFrom
	plan.compared = pairHours(rollupFrom, liveStart, liveFrom, shift, hourBuilds, dayBuilds)
	return plan, nil
}

// periodShift is how much earlier the period before a range of length is:
// that length in whole hours, and from a day on in whole days, so changes
// compare the same hours of the day.
func periodShift(length time.Duration) time.Duration {
	unit := time.Hour
	if length >= 24*time.Hour-rangeSlack {
		unit = 24 * time.Hour
	}
	return (length - rangeSlack + unit - 1).Truncate(unit)
}

// pairHours pairs the closed hours [from, to) with those shift earlier: hour
// by hour, or by whole days where the hours are gone. Hours from liveFrom on
// are read from raw logs. Nil when too few have a counterpart.
func pairHours(from, to, liveFrom time.Time, shift time.Duration, hours, days map[time.Time]Build) *comparedHours {
	result := &comparedHours{shift: shift, live: map[time.Time]bool{}}
	add := func(start time.Time, length time.Duration) {
		if result.hours == 0 {
			result.from = start
		}
		result.to = start.Add(length)
		result.hours += int(length / time.Hour)
	}
	for day := from.Truncate(24 * time.Hour); day.Before(to); day = day.Add(24 * time.Hour) {
		var paired []time.Time
		for hour := day; hour.Before(day.Add(24 * time.Hour)); hour = hour.Add(time.Hour) {
			_, known := hours[hour]
			_, knownBefore := hours[hour.Add(-shift)]
			if !hour.Before(from) && hour.Before(to) && knownBefore && (known || !hour.Before(liveFrom)) {
				paired = append(paired, hour)
			}
		}
		if !day.Before(from) && !day.Add(24*time.Hour).After(to) && shift%(24*time.Hour) == 0 {
			current, known := wholeDay(day, hours, days)
			before, knownBefore := wholeDay(day.Add(-shift), hours, days)
			if known && knownBefore {
				result.current.add(current)
				result.previous.add(before)
				add(day, 24*time.Hour)
				continue
			}
		}
		for _, hour := range paired {
			if hour.Before(liveFrom) {
				result.current.hours = append(result.current.hours, hour)
			} else {
				result.live[hour] = true
			}
			result.previous.hours = append(result.previous.hours, hour.Add(-shift))
			add(hour, time.Hour)
		}
	}
	closed := int(to.Sub(from) / time.Hour)
	if result.hours == 0 || float64(result.hours) < comparedCoverage*float64(closed) {
		return nil
	}
	result.complete = result.hours == closed
	return result
}

// wholeDay is the stored day, or its 24 hours.
func wholeDay(day time.Time, hours, days map[time.Time]Build) (bucketSelection, bool) {
	if _, ok := days[day]; ok {
		return bucketSelection{days: []time.Time{day}}, true
	}
	var selection bucketSelection
	for hour := day; hour.Before(day.Add(24 * time.Hour)); hour = hour.Add(time.Hour) {
		if _, ok := hours[hour]; !ok {
			return bucketSelection{}, false
		}
		selection.hours = append(selection.hours, hour)
	}
	return selection, true
}

// endOf is where the data of a range up to to ends. A range up to a moment
// ago means up to now, so viewers share its live read; one that ends in the
// last minute of an hour that is over (23:59:59) means the whole hour, which
// is stored.
func endOf(to, now time.Time) time.Time {
	hour := ceilHour(to)
	if !hour.After(now) && hour.Sub(to) <= time.Minute {
		return hour
	}
	if now.Sub(to) < liveCacheTTL {
		return now
	}
	return to
}

// selectBuckets picks the stored buckets covering [from, to): whole UTC
// days where a day is built (for top lists always, for counts only when
// wholeDays), single hours otherwise. A day whose hours are gone is read
// whole even when it is only partly in the range, and never next to its
// remaining hours. It counts the hours covered and those not summarised yet.
func selectBuckets(from, to time.Time, hours, days map[time.Time]Build, wholeDays bool,
) (totals, keys bucketSelection, covered, missing int) {
	for day := from.Truncate(24 * time.Hour); day.Before(to); day = day.Add(24 * time.Hour) {
		var built []time.Time
		inRange := 0
		for hour := day; hour.Before(day.Add(24 * time.Hour)); hour = hour.Add(time.Hour) {
			if hour.Before(from) || !hour.Before(to) {
				continue
			}
			inRange++
			if _, ok := hours[hour]; ok {
				built = append(built, hour)
			}
		}
		_, dayBuilt := days[day]
		complete := len(built) == inRange
		if !dayBuilt || complete && inRange < 24 {
			keys.hours, totals.hours = append(keys.hours, built...), append(totals.hours, built...)
			covered += len(built)
			missing += inRange - len(built)
			continue
		}
		covered += 24
		keys.days = append(keys.days, day)
		if complete && !wholeDays {
			totals.hours = append(totals.hours, built...)
		} else {
			totals.days = append(totals.days, day)
		}
	}
	return totals, keys, covered, missing
}

// liveScan reads the plan's live part, up to plan.end, from raw logs (cached 30 s, so Live
// mode and several viewers share one read), within liveScanBudget: a slice
// that fails or doesn't fit is left out and the live part marked partial,
// so the report still has the rollups.
func (s *Service) liveScan(ctx context.Context, settings *Settings, plan *rangePlan, now time.Time,
) (*rollup, LiveInfoDTO, error) {
	info := LiveInfoDTO{From: plan.liveFrom, To: plan.end}
	if !plan.liveFrom.Before(plan.end) {
		return newRollup(), info, nil
	}
	closedSlice := liveScanSlice
	if plan.sized > 0 && plan.sized < closedSlice {
		closedSlice = plan.sized
	}
	if split := s.splits.get(settings.ProjectID, now); split > 0 && split < closedSlice {
		closedSlice = split
	}
	// A slice that times out is split (down to minScanSlice) as the
	// builder's are; closed slices come from (and go to) the slice cache.
	request := scanRequest{
		projectID:      settings.ProjectID,
		from:           plan.liveFrom,
		to:             plan.end,
		keysFrom:       plan.keysFrom,
		bucket:         plan.liveBucket,
		options:        optionsOf(settings),
		timeout:        liveScanTimeout,
		partial:        true,
		splitOnTimeout: true,
		cache:          s.slices,
		closedBefore:   now.Add(-buildLag()),
	}
	// Up to now, reads within 30 seconds share a result; a past end is exact.
	endKey := fmt.Sprintf("to %d", plan.end.UnixNano())
	if plan.end.Equal(now) {
		endKey = fmt.Sprintf("now %d", now.Unix()/30)
	}
	key := fmt.Sprintf("%s|%d|%s|%d|%d|%d", settings.ProjectID, plan.liveFrom.Unix(), endKey,
		int64(plan.liveBucket), plan.keysFrom.Unix(), settings.UpdatedAt.UnixNano())
	entry, cached, err := s.live.get(ctx, key, func() (*rollup, error) {
		started := time.Now()
		request.deadline = started.Add(liveScanBudget)
		request.windows = s.slices.reuse(request, liveWindows(plan.liveFrom, plan.end, closedSlice))
		result, err := runScan(s.logs(), request)
		if result == nil {
			return nil, err
		}
		if err != nil {
			logger.GetLogger().Warn("web analytics live read is partial", "projectId", settings.ProjectID,
				"from", request.from.Format(time.RFC3339), "to", request.to.Format(time.RFC3339),
				"rowsRead", result.rowsRead, "durationMs", time.Since(started).Milliseconds(), "error", err)
		}
		geo := s.geo
		if !settings.GeoEnabled {
			geo = nil
		}
		result.finish(geo, settings.ExcludeBots)
		return result, nil
	})
	if err != nil {
		return nil, info, err
	}
	if plan.end.Equal(now) {
		info.To = entry.to
	}
	info.Rows, info.DurationMs, info.Cached = entry.result.rowsRead, entry.durationMs, cached
	info.Partial = entry.result.partial
	return entry.result, info, nil
}

func (s *Service) heatmap(ctx context.Context, projectID uuid.UUID, filter keyFilter, live *rollup,
	inFilter func(src, host string) bool, now time.Time) ([]HourCountDTO, error) {
	end := now.Truncate(time.Hour).Add(time.Hour)
	start := end.Add(-7 * 24 * time.Hour)
	counts, err := s.repo.hourlyRequests(ctx, projectID, start, end, filter)
	if err != nil {
		return nil, err
	}
	// A summarised hour without requests is a 0; one that isn't summarised
	// is left out.
	built, err := s.repo.builds(ctx, projectID, granularityHour, start, end)
	if err != nil {
		return nil, err
	}
	for hour := range built {
		if _, ok := counts[hour]; !ok {
			counts[hour] = 0
		}
	}
	// Live hours that are also stored (a short range reads closed hours
	// raw too) count once, from the rollup.
	stored := make(map[time.Time]bool, len(counts))
	for hour := range counts {
		stored[hour] = true
	}
	for key, agg := range live.totals {
		hour := key.bucket.Truncate(time.Hour)
		if inFilter(key.src, key.host) && !hour.Before(start) && !stored[hour] {
			counts[hour] += agg.requests
		}
	}
	result := make([]HourCountDTO, 0, len(counts))
	for hour, requests := range counts {
		result = append(result, HourCountDTO{Hour: hour, Requests: requests})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Hour.Before(result[j].Hour) })
	return result, nil
}

// panels merges the stored top lists of the selection with the live part.
func (s *Service) panels(ctx context.Context, projectID uuid.UUID, plan *rangePlan, filter keyFilter, live *rollup,
	inFilter func(src, host string) bool, overall *totalsAgg, totalRows []TotalsRow, settings *Settings,
) (PanelsDTO, error) {
	merged := keySet{}
	ranked, err := s.repo.rankedKeys(ctx, projectID, plan.keys, filter, panelRows*2)
	if err != nil {
		return PanelsDTO{}, err
	}
	var sketchDimList []int16
	var sketchKeys []string
	for _, row := range ranked {
		agg := &keyAgg{hits: row.Hits, bytes: row.Bytes, e5: row.Errors5xx, referred: row.Referred, extra: row.Extra}
		if row.LastSeen != nil {
			agg.lastSeen = row.LastSeen.UTC()
		}
		if sketchDims[int(row.Dim)] {
			agg.visitors = sketch.NewHLL(keyPrecision)
			sketchDimList = append(sketchDimList, row.Dim)
			sketchKeys = append(sketchKeys, row.Key)
		}
		merged.add(int(row.Dim), row.Key, agg)
	}
	sketches, err := s.repo.keySketches(ctx, projectID, plan.keys, filter, sketchDimList, sketchKeys)
	if err != nil {
		return PanelsDTO{}, err
	}
	for _, row := range sketches {
		if existing := merged[int(row.Dim)][row.Key]; existing != nil && existing.visitors != nil {
			if visitors, err := sketch.ParseHLL(row.VisitorsHLL, keyPrecision); err == nil {
				existing.visitors.Merge(visitors)
			}
		}
	}
	for sh, set := range live.keys {
		if !inFilter(sh.src, sh.host) {
			continue
		}
		for dim, list := range set {
			for key, agg := range list {
				merged.add(dim, key, agg)
			}
		}
	}

	visitorsKnown := overall.with[withClient] > 0
	rows := func(dim int) []RowDTO {
		list := merged[dim]
		result := make([]RowDTO, 0, min(len(list), panelRows))
		for _, key := range topKeys(list, panelRows) {
			agg := list[key]
			row := RowDTO{Key: key, Hits: agg.hits, Bytes: agg.bytes, Errors5xx: agg.e5}
			if agg.visitors != nil && visitorsKnown {
				// An estimate: never more visitors than requests.
				visitors := min(agg.visitors.Estimate(), agg.hits)
				row.Visitors = &visitors
			}
			switch dim {
			case dimNotFound:
				lastSeen := agg.lastSeen
				if !lastSeen.IsZero() {
					row.LastSeen = &lastSeen
				}
				row.Tag = notFoundTag(key, agg.referred)
			case dimReferrer:
				row.Tag = referrerTag(key)
			case dimIP:
				row.Country = agg.extra
			}
			result = append(result, row)
		}
		return result
	}
	panels := PanelsDTO{
		Pages: rows(dimPage), NotFound: rows(dimNotFound), Static: rows(dimStatic), Referrers: rows(dimReferrer),
		IPs: rows(dimIP), Browsers: rows(dimBrowser), Systems: rows(dimOS), Devices: rows(dimDevice),
		Countries: rows(dimCountry), Methods: rows(dimMethod), Protocols: rows(dimProtocol), TLS: rows(dimTLS),
		Status: rows(dimStatus), Crawlers: rows(dimCrawler),
	}
	if !settings.GeoEnabled {
		panels.Countries = []RowDTO{}
	}
	panels.VHosts = vhostRows(totalRows, live, plan, inFilter)
	return panels, nil
}

func (s *Service) geoDTO(settings *Settings) GeoDTO {
	info := s.geo.Info()
	return GeoDTO{Enabled: settings.GeoEnabled, Available: info.Available, DatabaseType: info.DatabaseType,
		Attribution: dbipAttribution, Error: info.Error}
}

// sourceDTOs lists the canonical sources: those seen within
// sourceListWindow or with requests in the range, busiest first. Without
// perSource (the settings) it lists merged ones too, to unmerge them.
func (s *Service) sourceDTOs(view *sourceView, perSource map[string]*totalsAgg, hosts map[string]map[string]int64,
	now time.Time) []SourceDTO {
	var total int64
	for _, agg := range perSource {
		total += agg.requests
	}
	result := []SourceDTO{}
	for key, source := range view.byKey {
		if perSource != nil && view.canonical[key] != key {
			continue
		}
		stats := perSource[key]
		lastSeen := source.LastSeen
		for _, child := range view.children[key] {
			if seen := view.byKey[child].LastSeen; seen.After(lastSeen) {
				lastSeen = seen
			}
		}
		if stats == nil && perSource != nil && now.Sub(lastSeen) > sourceListWindow {
			continue
		}
		dto := sourceDTO(source, view)
		dto.LastSeen = lastSeen
		if stats != nil {
			dto.Requests = stats.requests
			if total > 0 {
				dto.Share = float64(stats.requests) / float64(total)
			}
			dto.HasBytes = stats.with[withBytes] > 0
			dto.HasReferrer = stats.with[withReferer] > 0
			dto.HasUserAgent = stats.with[withUA] > 0
			dto.HasDuration = stats.with[withDuration] > 0
			dto.HasTLS = stats.with[withTLS] > 0
			if stats.format != "" {
				format := decodeFormat(stats.formatText())
				dto.Format, dto.Fields, dto.AllFields = format.Dialect, format.Fields, format.used()
				dto.Kind = kindOf(source, format.Dialect)
				dto.PrivateClients = format.Private
			}
		}
		dto.Hosts = topHosts(hosts[key], 10)
		result = append(result, dto)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Requests != result[j].Requests {
			return result[i].Requests > result[j].Requests
		}
		return result[i].Name < result[j].Name
	})
	return result
}

func sourceDTO(source *Source, view *sourceView) SourceDTO {
	identity, attributes := identityOf(source)
	format := decodeFormat(source.Format)
	dto := SourceDTO{
		Key:            source.SourceKey,
		Name:           displayName(source),
		DefaultName:    identity.Name,
		IdentifiedBy:   source.IdentifiedBy,
		Identity:       attributes,
		Kind:           kindOf(source, format.Dialect),
		Format:         format.Dialect,
		Fields:         format.Fields,
		AllFields:      format.used(),
		Merged:         []MergedSourceDTO{},
		Where:          whereOf(identity),
		Hosts:          []string{},
		MergedFrom:     append([]string{}, view.children[source.SourceKey]...),
		FirstSeen:      source.FirstSeen.UTC(),
		LastSeen:       source.LastSeen.UTC(),
		HasBytes:       format.Fields[fieldBytes] != "",
		HasReferrer:    format.Fields[fieldReferer] != "",
		HasUserAgent:   format.Fields[fieldUA] != "",
		HasDuration:    format.Fields[fieldDuration] != "",
		HasTLS:         format.Fields[fieldTLS] != "",
		PrivateClients: format.Private,
		CountInTotals:  source.CountInTotals,
	}
	for _, key := range view.children[source.SourceKey] {
		child := view.byKey[key]
		_, childAttributes := identityOf(child)
		dto.Merged = append(dto.Merged, MergedSourceDTO{Key: key, IdentifiedBy: child.IdentifiedBy,
			Identity: childAttributes})
	}
	if source.MergedInto != nil {
		dto.MergedInto = *source.MergedInto
	}
	return dto
}

func identityOf(source *Source) (sourceIdentity, []AttributeDTO) {
	var identity sourceIdentity
	_ = json.Unmarshal(source.Identity, &identity)
	attributes := make([]AttributeDTO, 0, len(identity.Attributes))
	for _, pair := range identity.Attributes {
		attributes = append(attributes, AttributeDTO{Name: pair[0], Value: pair[1]})
	}
	return identity, attributes
}

func newSourceView(sources []Source) *sourceView {
	view := &sourceView{byKey: map[string]*Source{}, canonical: map[string]string{}, children: map[string][]string{}}
	for i := range sources {
		view.byKey[sources[i].SourceKey] = &sources[i]
	}
	for key, source := range view.byKey {
		view.canonical[key] = key
		if source.MergedInto != nil {
			if target := view.byKey[*source.MergedInto]; target != nil && target.MergedInto == nil {
				view.canonical[key] = target.SourceKey
				view.children[target.SourceKey] = append(view.children[target.SourceKey], key)
			}
		}
	}
	for _, children := range view.children {
		sort.Strings(children)
	}
	return view
}

func (v *sourceView) canonicalOf(key string) string {
	if canonical, ok := v.canonical[key]; ok {
		return canonical
	}
	return key
}

// selection resolves requested canonical keys to themselves and every raw
// key that counts as them. Empty means every source counted in totals (all
// of them when none is); a merged source goes where its target goes.
func (v *sourceView) selection(requested []string) (selected, raw []string) {
	want := map[string]bool{}
	for _, key := range requested {
		if key = strings.TrimSpace(key); key != "" {
			want[v.canonicalOf(key)] = true
		}
	}
	if len(want) == 0 {
		for key, source := range v.byKey {
			if v.canonical[key] == key && source.CountInTotals {
				want[key] = true
			}
		}
	}
	raw = []string{}
	selected = []string{}
	for key := range v.byKey {
		canonical := v.canonical[key]
		if len(want) == 0 || want[canonical] {
			raw = append(raw, key)
			if canonical == key {
				selected = append(selected, key)
			}
		}
	}
	sort.Strings(selected)
	sort.Strings(raw)
	return selected, raw
}

// liveSources are the sources a live scan saw, to list new ones at once.
func liveSources(projectID uuid.UUID, result *rollup) []Source {
	seen := map[string]Source{}
	for key, agg := range result.totals {
		if _, ok := seen[key.src]; !ok {
			seen[key.src] = *sourceOf(projectID, key.src, agg, key.bucket)
		}
	}
	list := make([]Source, 0, len(seen))
	for _, source := range seen {
		list = append(list, source)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].SourceKey < list[j].SourceKey })
	return list
}

// rekey is a scan's rollup keyed by stored source keys, as rollups are.
func rekey(result *rollup) *rollup {
	out := newRollup()
	out.rowsRead = result.rowsRead
	for key, agg := range result.totals {
		out.totals[bucketKey{key.bucket, sourceKey(key.src), key.host}] = agg
	}
	for sh, set := range result.keys {
		out.keys[srcHost{sourceKey(sh.src), sh.host}] = set
	}
	return out
}

func totalsDTO(agg *totalsAgg, view *sourceView, rawSelected []string, perSource map[string]*totalsAgg) TotalsDTO {
	dto := TotalsDTO{Requests: agg.requests, Failed: agg.s4 + agg.s5, NotFound: agg.notFound, Bytes: agg.bytes,
		BytesKnown: agg.with[withBytes] > 0, BotRequests: agg.bots, DurationSources: []string{}}
	if agg.with[withClient] > 0 {
		visitors := agg.visitors.Estimate()
		dto.Visitors = &visitors
	}
	if !agg.viewsUnknown {
		views := agg.pageViews
		dto.PageViews = &views
	}
	if p95, ok := percentile(agg.hist, 0.95); ok {
		dto.P95Ms = &p95
	}
	seen := map[string]bool{}
	for _, key := range rawSelected {
		canonical := view.canonicalOf(key)
		if stats := perSource[canonical]; stats != nil && stats.with[withDuration] > 0 && !seen[canonical] {
			seen[canonical] = true
			dto.DurationSources = append(dto.DurationSources, canonical)
		}
	}
	sort.Strings(dto.DurationSources)
	return dto
}

func seriesDTO(series map[time.Time]*totalsAgg, plan *rangePlan) []BucketDTO {
	result := []BucketDTO{}
	for start := plan.from.Truncate(plan.bucket); start.Before(plan.end); start = start.Add(plan.bucket) {
		agg := series[start]
		bucket := BucketDTO{Start: start, Live: !plan.short && start.Add(plan.bucket).After(plan.liveFrom)}
		if agg != nil {
			bucket.Requests, bucket.Status2, bucket.Status3 = agg.requests, agg.s2, agg.s3
			bucket.Status4, bucket.Status5, bucket.Other, bucket.Bytes = agg.s4, agg.s5, agg.sOther, agg.bytes
			bucket.Visitors = agg.visitors.Estimate()
		}
		result = append(result, bucket)
	}
	return result
}

func vhostRows(totalRows []TotalsRow, live *rollup, plan *rangePlan, inFilter func(src, host string) bool) []RowDTO {
	byHost := map[string]*RowDTO{}
	add := func(host string, bucket time.Time, agg *totalsAgg) {
		if (plan.short && bucket.Before(plan.from)) || host == "" {
			return
		}
		row := byHost[host]
		if row == nil {
			row = &RowDTO{Key: host}
			byHost[host] = row
		}
		row.Hits += agg.requests
		row.Bytes += agg.bytes
		row.Errors5xx += agg.s5
	}
	for _, row := range totalRows {
		if inFilter(row.SourceKey, row.Host) {
			add(row.Host, row.BucketStart.UTC(), row.aggregate())
		}
	}
	for key, agg := range live.totals {
		if inFilter(key.src, key.host) {
			add(key.host, key.bucket, agg)
		}
	}
	result := make([]RowDTO, 0, len(byHost))
	for _, row := range byHost {
		result = append(result, *row)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Hits != result[j].Hits {
			return result[i].Hits > result[j].Hits
		}
		return result[i].Key < result[j].Key
	})
	if len(result) > panelRows {
		result = result[:panelRows]
	}
	return result
}

// hostList is the Host picker: hosts of the selected sources, busiest first.
func hostList(hosts map[string]map[string]int64, selected []string, view *sourceView) []HostDTO {
	sum := map[string]int64{}
	for _, key := range selected {
		for host, requests := range hosts[view.canonicalOf(key)] {
			if host != "" {
				sum[host] += requests
			}
		}
	}
	result := make([]HostDTO, 0, len(sum))
	for host, requests := range sum {
		result = append(result, HostDTO{Host: host, Requests: requests})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Requests != result[j].Requests {
			return result[i].Requests > result[j].Requests
		}
		return result[i].Host < result[j].Host
	})
	return result
}

func topHosts(hosts map[string]int64, n int) []string {
	list := make([]string, 0, len(hosts))
	for host := range hosts {
		if host != "" {
			list = append(list, host)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if hosts[list[i]] != hosts[list[j]] {
			return hosts[list[i]] > hosts[list[j]]
		}
		return list[i] < list[j]
	})
	if len(list) > n {
		list = list[:n]
	}
	return list
}

// percentile interpolates the q-th quantile inside its histogram bucket.
func percentile(hist []int64, q float64) (float64, bool) {
	var total int64
	for _, count := range hist {
		total += count
	}
	if total == 0 {
		return 0, false
	}
	target := q * float64(total)
	var cumulative float64
	for i, count := range hist {
		next := cumulative + float64(count)
		if next >= target && count > 0 {
			lower := 0.0
			if i > 0 {
				lower = durationBoundsMs[i-1]
			}
			upper := lower * 2
			if i < len(durationBoundsMs) {
				upper = durationBoundsMs[i]
			}
			return lower + (upper-lower)*(target-cumulative)/float64(count), true
		}
		cumulative = next
	}
	return durationBoundsMs[len(durationBoundsMs)-1], true
}

func schemaDTO() []SchemaFieldDTO {
	result := make([]SchemaFieldDTO, 0, len(accessFields))
	for _, field := range accessFields {
		var aliases []string
		for _, alias := range field.inBody() {
			if !slices.Contains(aliases, alias.name) {
				aliases = append(aliases, alias.name)
			}
		}
		result = append(result, SchemaFieldDTO{Name: field.name, Label: field.label, Aliases: aliases})
	}
	return result
}

// kindOf names the web server: from the service name the generated
// configs set, else the log format.
func kindOf(source *Source, dialect string) string {
	var identity sourceIdentity
	_ = json.Unmarshal(source.Identity, &identity)
	for _, candidate := range []string{identity.Service, identity.Name} {
		lower := strings.ToLower(candidate)
		for _, known := range []struct{ marker, kind string }{
			{"aws-alb", "AWS ALB"}, {"aws-s3-access", "AWS S3"}, {"nginx", "Nginx"}, {"apache", "Apache HTTP Server"}, {"httpd", "Apache HTTP Server"},
			{"envoy", "Envoy"}, {"traefik", "Traefik"}, {"haproxy", "HAProxy"}, {"iis", "IIS"}, {"caddy", "Caddy"},
		} {
			if strings.Contains(lower, known.marker) {
				return known.kind
			}
		}
	}
	switch dialect {
	case "JSON (Envoy)", "Envoy (text)":
		return "Envoy"
	case "JSON (Traefik)":
		return "Traefik"
	case "W3C (IIS)":
		return "IIS"
	case "OTel names":
		return "Custom (OTLP)"
	}
	return "Web server"
}

// whereOf says where a source runs.
func whereOf(identity sourceIdentity) string {
	var parts []string
	attributes := map[string]string{}
	for _, pair := range identity.Attributes {
		attributes[pair[0]] = pair[1]
	}
	cluster := firstNonEmpty(attributes["k8s_cluster_name"], identity.Cluster)
	namespace := firstNonEmpty(attributes["k8s_namespace_name"], identity.Namespace)
	if cluster != "" {
		parts = append(parts, cluster)
	}
	if namespace != "" {
		workload := ""
		for _, kind := range workloadKinds {
			if name := attributes[kind.attr]; name != "" {
				workload = " " + kind.kind
			}
		}
		parts = append(parts, namespace+workload)
	}
	if host := firstNonEmpty(attributes["host_name"], identity.HostName); host != "" && cluster == "" {
		parts = append(parts, host)
	}
	return strings.Join(parts, " · ")
}

func displayName(source *Source) string {
	if source.Name != "" {
		return source.Name
	}
	var identity sourceIdentity
	_ = json.Unmarshal(source.Identity, &identity)
	if identity.Name != "" {
		return identity.Name
	}
	return source.SourceKey
}

func retentionText(days int) string {
	if days == 0 {
		return "like the logs"
	}
	return fmt.Sprintf("%d days", days)
}

func seriesBucket(length time.Duration) time.Duration {
	switch {
	case length <= 48*time.Hour:
		return time.Hour
	case length <= 8*24*time.Hour:
		return 6 * time.Hour
	default:
		return 24 * time.Hour
	}
}

func ceilHour(t time.Time) time.Time {
	floor := t.Truncate(time.Hour)
	if floor.Equal(t) {
		return t
	}
	return floor.Add(time.Hour)
}

func mergeInto[K comparable](target map[K]*totalsAgg, key K, agg *totalsAgg) {
	existing := target[key]
	if existing == nil {
		existing = newTotals()
		target[key] = existing
	}
	existing.merge(agg)
}

func contains(list []string, value string) bool {
	index := sort.SearchStrings(list, value)
	return index < len(list) && list[index] == value
}

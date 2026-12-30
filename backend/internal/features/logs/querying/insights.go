package logs_querying

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"obzly/internal/authz"
	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

// The Logs page's Patterns, Volume & noise and Health map tabs and its
// "Explain this spike" panel. Counts are grouped counts on the per-minute
// counts' dimensions, so they read logs_1m where segments have it (raw logs
// only for the uncompacted tail; Health map by host is the exception, as
// host_name is not a per-minute dimension). The merge picks the top keys, or
// the keys a comparison flags, in SQL: only those reach Go, however many
// patterns or pods there are.
const (
	insightCacheKeyPrefix = "logs:insight:"
	insightCacheTTL       = time.Minute
	// insightMaxRange bounds every range an insight reads.
	insightMaxRange = 31 * 24 * time.Hour
	// insightGroupLimit: the aggregation's row cap; reaching it marks a
	// response partial.
	insightGroupLimit = 10_000
	// trendNewCandidates: patterns absent in the compared window whose
	// previous 7 days are checked (by an IN filter, not a 7-day count of every
	// pattern); more mark the response partial and NewCount a lower bound.
	trendNewCandidates = 2_000

	trendMaxBuckets   = 60
	trendDefaultLimit = 30
	trendMaxLimit     = 50
	// trendMaxListed caps the patterns whose series are read: with
	// trendMaxBuckets (+1 for alignment) it stays under insightGroupLimit.
	trendMaxListed = 150
	// trendMinCount: fewest lines for a pattern to be new or spiking (or,
	// in the earlier window, dropping).
	trendMinCount   = 5
	trendMaxService = 5

	explainDefaultMinCount = 20
	explainMaxFields       = 12
	explainMaxPatterns     = 5

	healthMaxTiles = 150
	// healthMaxGroups: (group, workload, service) keys read, most lines
	// first; more mark the map partial.
	healthMaxGroups = 5_000

	day  = 24 * time.Hour
	week = 7 * day

	// insightIncompleteTTL: an answer that misses logs is asked for again
	// soon, though not by every caller while the brokers are slow.
	insightIncompleteTTL = 10 * time.Second

	// An insight slower than this logs each step's time, which tells a slow
	// view's per-minute counts, raw tail and sample reads apart.
	insightSlowLog = 10 * time.Second
)

var (
	trendBucketChoices = []time.Duration{
		time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour,
		3 * time.Hour, 6 * time.Hour, 12 * time.Hour, day,
	}
	errorLevels       = map[string]bool{"error": true, "fatal": true, "critical": true}
	warnLevels        = map[string]bool{"warn": true, "warning": true}
	generatedNamePart = regexp.MustCompile(logs_core.GeneratedNamePartPattern)
	// explainDimensions: each counted on its own; pods add their ReplicaSet.
	explainDimensions = []string{
		"service_name", "k8s_namespace_name", "k8s_container_name", "k8s_pod_name", "level",
		logs_core.ReplicaSetField,
	}
)

// counter runs an insight's aggregations, remembering whether any reached
// the row cap. Its aggregations may run concurrently.
type counter struct {
	ctx       context.Context
	projectID uuid.UUID
	budget    int64
	partial   atomic.Bool
	// incomplete: a count missed some of the newest logs.
	incomplete atomic.Bool
	started    time.Time
	mu         sync.Mutex
	steps      []string
}

// insightFlights: one computation per cache key at a time; the Logs page's
// tabs and several users opening the same view no longer each read it.
var insightFlights singleflight.Group

// ExecutePatternTrends is the Patterns tab: pattern counts per bucket, with
// each pattern's level, services, sample and change against earlier windows.
func (s *LogQueryService) ExecutePatternTrends(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.PatternTrendsRequestDTO,
	user *users_models.User,
) (*logs_core.PatternTrendsResponseDTO, error) {
	release, err := s.beginInsight(ctx, projectID, user, request.Query, request.TimeRange)
	if err != nil {
		return nil, err
	}
	defer release()

	from, to := wholeMinuteRange(request.TimeRange)
	normalized := *request
	normalized.TimeRange = &logs_core.TimeRangeDTO{From: &from, To: &to}
	normalized.BucketMs = trendBucket(request.BucketMs, to.Sub(from)).Milliseconds()
	normalized.Limit = clampInt(request.Limit, trendDefaultLimit, trendMaxLimit)
	return cachedInsight(
		ctx,
		s,
		insightKey("trends", projectID, normalized),
		func() (*logs_core.PatternTrendsResponseDTO, error) {
			return s.patternTrends(ctx, projectID, &normalized)
		},
	)
}

// ExecuteExplain lists the field values over-represented in the current
// range against the baseline - or, when it holds clearly fewer lines, those
// that lost the largest share - and the message patterns behind it.
func (s *LogQueryService) ExecuteExplain(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.ExplainRequestDTO,
	user *users_models.User,
) (*logs_core.ExplainResponseDTO, error) {
	release, err := s.beginInsight(ctx, projectID, user, request.Query, request.Current, request.Baseline)
	if err != nil {
		return nil, err
	}
	defer release()

	minCount := request.MinCount
	if minCount <= 0 {
		minCount = explainDefaultMinCount
	}
	c := s.newCounter(ctx, projectID)
	defer s.logSlowInsight("explain", c)
	// Changed messages are read alongside.
	var changes *logs_core.PatternChangesResponseDTO
	changesRead, _ := errgroup.WithContext(ctx)
	changesRead.Go(func() (err error) {
		changes, err = logs_core.GetLogCoreRepository().ExecutePatternChanges(ctx, projectID,
			&logs_core.PatternChangesRequestDTO{
				Query: request.Query, Current: request.Current, Baseline: request.Baseline,
				MinCount: request.MinCount, Limit: explainMaxPatterns, ScanBudget: c.budget,
			})
		return err
	})
	defer func() { _ = changesRead.Wait() }()

	// A value's gain: its share of the current lines less its baseline share.
	gain := "(COALESCE(w0::DOUBLE / NULLIF(t0, 0), 0) - COALESCE(w1::DOUBLE / NULLIF(t1, 0), 0))"
	current := logs_core.CountWindowDTO{From: *request.Current.From, To: *request.Current.To}
	baseline := logs_core.CountWindowDTO{From: *request.Baseline.From, To: *request.Baseline.To}
	counted, err := c.count(&logs_core.GroupWindowsRequestDTO{
		Query: request.Query, GroupSets: explainDimensions,
		Windows: []logs_core.CountWindowDTO{current, baseline},
		Selections: []logs_core.GroupSelectionDTO{
			{
				Where:     "NOT ends_with(key, chr(31)) AND w0 >= ? AND " + gain + " > 0",
				WhereArgs: []any{minCount}, OrderBy: gain + " DESC", Limit: explainMaxFields,
			},
			{
				Where:     "NOT ends_with(key, chr(31)) AND w1 >= ? AND " + gain + " < 0",
				WhereArgs: []any{minCount}, OrderBy: gain + " ASC", Limit: explainMaxFields,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	curTotal, baseTotal := counted.Totals[0], counted.Totals[1]
	first, err := logs_core.GetLogCoreRepository().FirstLogTime(projectID)
	if err != nil {
		return nil, err
	}
	scale, enoughHistory := logs_core.BaselineScale(current, baseline, first)
	compared := logs_core.PatternComparison{Scale: scale}
	shrank := enoughHistory && !counted.Incomplete && compared.ClearlyLower(curTotal, baseTotal)

	response := &logs_core.ExplainResponseDTO{
		CurrentTotal: curTotal, BaselineTotal: baseTotal, Fields: []logs_core.ExplainFieldDTO{},
		Partial: c.partial.Load(), Incomplete: c.incomplete.Load(), Shrank: shrank,
		Patterns: []logs_core.PatternChangeDTO{},
	}
	type scored struct {
		field logs_core.ExplainFieldDTO
		gain  float64
	}
	var candidates []scored
	rows, direction := counted.Selections[0].Rows, 1.0
	if shrank {
		rows, direction = counted.Selections[1].Rows, -1.0
	}
	for _, row := range rows {
		parts := logs_core.SplitGroupKey(row.Key, 2)
		dimension, err := strconv.Atoi(parts[0])
		if err != nil || dimension < 0 || dimension >= len(explainDimensions) {
			continue
		}
		field := logs_core.ExplainFieldDTO{
			Field: explainDimensions[dimension], Value: parts[1], Current: row.Counts[0], Baseline: row.Counts[1],
		}
		if curTotal > 0 {
			field.CurrentShare = float64(field.Current) / float64(curTotal)
		}
		if baseTotal > 0 {
			field.BaselineShare = float64(field.Baseline) / float64(baseTotal)
		}
		candidates = append(candidates, scored{field, direction * (field.CurrentShare - field.BaselineShare)})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].gain != candidates[j].gain {
			return candidates[i].gain > candidates[j].gain
		}
		if candidates[i].field.Field != candidates[j].field.Field {
			return candidates[i].field.Field < candidates[j].field.Field
		}
		return candidates[i].field.Value < candidates[j].field.Value
	})
	for _, candidate := range candidates {
		response.Fields = append(response.Fields, candidate.field)
	}
	if err := changesRead.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The fields still answer: reading the messages costs more.
		s.logger.Warn("failed to read the patterns behind a change", slog.String("error", err.Error()))
		return response, nil
	}
	response.Patterns = explainPatterns(changes.Changes, compared, shrank)
	return response, nil
}

// explainPatterns is the changes with the most extra lines or, when lines
// went missing, the most of those.
func explainPatterns(
	changes []logs_core.PatternChangeDTO, compared logs_core.PatternComparison, shrank bool,
) []logs_core.PatternChangeDTO {
	picked := []logs_core.PatternChangeDTO{}
	for _, change := range changes {
		if (change.Change == logs_core.PatternChangeDrop) == shrank {
			picked = append(picked, change)
		}
	}
	moved := func(change logs_core.PatternChangeDTO) float64 {
		return math.Abs(float64(change.Current) - compared.Expected(change.Baseline))
	}
	slices.SortStableFunc(picked, func(a, b logs_core.PatternChangeDTO) int { return cmp.Compare(moved(b), moved(a)) })
	return picked[:min(len(picked), explainMaxPatterns)]
}

// ExecuteVolume is the Volume & noise tab: lines per day by service, by
// level, today against yesterday, bytes per line and the noisiest patterns.
func (s *LogQueryService) ExecuteVolume(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.VolumeRequestDTO,
	user *users_models.User,
) (*logs_core.VolumeResponseDTO, error) {
	release, err := s.beginInsight(ctx, projectID, user, nil)
	if err != nil {
		return nil, err
	}
	defer release()

	days := clampInt(request.Days, volumeDefaultDays, volumeMaxDays)
	now := time.Now().UTC().Truncate(time.Minute)
	return cachedInsight(
		ctx,
		s,
		insightKey("volume2", projectID, []any{days, now}),
		func() (*logs_core.VolumeResponseDTO, error) {
			response, err := s.volume(ctx, projectID, days, now)
			if err != nil {
				return nil, err
			}
			response.RetentionDays, err = s.logRetentionDays(projectID)
			return response, err
		},
	)
}

// ExecuteHealthMap is the Health map tab: lines, error and warning lines per
// workload (or service), grouped by namespace (or host).
func (s *LogQueryService) ExecuteHealthMap(
	ctx context.Context,
	projectID uuid.UUID,
	request *logs_core.HealthMapRequestDTO,
	user *users_models.User,
) (*logs_core.HealthMapResponseDTO, error) {
	switch request.GroupBy {
	case logs_core.HealthMapByKubernetes, logs_core.HealthMapByHost, logs_core.HealthMapByService:
	default:
		return nil, &ValidationError{
			Code: logs_core.ErrorInvalidQueryStructure, Message: `groupBy must be "k8s", "host" or "service"`,
		}
	}
	release, err := s.beginInsight(ctx, projectID, user, request.Query, request.TimeRange)
	if err != nil {
		return nil, err
	}
	defer release()

	from, to := wholeMinuteRange(request.TimeRange)
	normalized := *request
	normalized.TimeRange = &logs_core.TimeRangeDTO{From: &from, To: &to}
	return cachedInsight(
		ctx,
		s,
		insightKey("health", projectID, normalized),
		func() (*logs_core.HealthMapResponseDTO, error) {
			return s.healthMap(ctx, projectID, &normalized)
		},
	)
}

// WorkloadOfPod is logs_core.WorkloadOfPod.
func WorkloadOfPod(pod string) string { return logs_core.WorkloadOfPod(pod) }

// ReplicaSetOfPod is a Deployment pod's ReplicaSet (<name>-<hash>), "" for
// any other pod.
func ReplicaSetOfPod(pod string) string {
	if !generatedNamePart.MatchString(pod) {
		return ""
	}
	replicaSet := generatedNamePart.ReplaceAllString(pod, "")
	if !generatedNamePart.MatchString(replicaSet) {
		return ""
	}
	return replicaSet
}

func (s *LogQueryService) patternTrends(
	ctx context.Context, projectID uuid.UUID, request *logs_core.PatternTrendsRequestDTO,
) (*logs_core.PatternTrendsResponseDTO, error) {
	from, to := *request.TimeRange.From, *request.TimeRange.To
	end := to.Add(-time.Nanosecond)
	bucket := time.Duration(request.BucketMs) * time.Millisecond
	c := s.newCounter(ctx, projectID)
	defer s.logSlowInsight("patterns", c)
	hashField := logs_core.PatternHashField

	// Every line's series doesn't depend on the patterns: read alongside.
	var totals map[string]map[int64]int64
	totalsRead, _ := errgroup.WithContext(ctx)
	totalsRead.Go(func() (err error) {
		totals, err = c.series(request.Query, "", from, end, bucket)
		return err
	})
	defer func() { _ = totalsRead.Wait() }()

	first, err := logs_core.GetLogCoreRepository().FirstLogTime(projectID)
	if err != nil {
		return nil, err
	}
	compared := compareTrends(from, end, first)

	// Each pattern's lines now (w0) and in the compared window (w1), compared
	// in the merge: the biggest, the new candidates, the spiking and the
	// dropping patterns come back, and how many of each.
	named := "length(key) > 0"
	spikes, drops := compared.spikes.Spikes(request.Limit), compared.drops.Drops(request.Limit)
	spikes.Where, drops.Where = named+" AND "+spikes.Where, named+" AND "+drops.Where
	counted, err := c.count(&logs_core.GroupWindowsRequestDTO{
		Query: request.Query, GroupField: hashField,
		Windows: []logs_core.CountWindowDTO{{From: from, To: end}, compared.window},
		Selections: []logs_core.GroupSelectionDTO{
			{Where: named + " AND w0 > 0", Limit: request.Limit},
			{
				Where: named + " AND w1 = 0 AND w0 >= ?", WhereArgs: []any{trendMinCount},
				Limit: trendNewCandidates,
			},
			spikes, drops,
		},
	})
	if err != nil {
		return nil, err
	}
	if !compared.enoughHistory {
		counted.Selections[1] = logs_core.GroupSelectionResultDTO{}
		counted.Selections[2], counted.Selections[3] = counted.Selections[1], counted.Selections[1]
	}
	if c.incomplete.Load() {
		// Rows that can't be read now would look like patterns that stopped.
		counted.Selections[3] = logs_core.GroupSelectionResultDTO{}
	}
	current, yesterday := map[string]int64{}, map[string]int64{}
	keysOf := func(selection logs_core.GroupSelectionResultDTO) []string {
		keys := make([]string, 0, len(selection.Rows))
		for _, row := range selection.Rows {
			current[row.Key], yesterday[row.Key] = row.Counts[0], row.Counts[1]
			keys = append(keys, row.Key)
		}
		return keys
	}
	top, candidates := keysOf(counted.Selections[0]), keysOf(counted.Selections[1])
	rising, falling := keysOf(counted.Selections[2]), keysOf(counted.Selections[3])

	// The 7 days before the range, only for the patterns that need it: a
	// candidate is new only without any line there, and else spikes against
	// their average.
	checked := unique(candidates, top, rising, falling)
	before := map[string]int64{}
	if len(checked) > 0 {
		weekCounts, err := c.count(&logs_core.GroupWindowsRequestDTO{
			Query: request.Query, GroupField: hashField, Keys: checked,
			Windows:    []logs_core.CountWindowDTO{{From: from.Add(-week), To: from.Add(-time.Nanosecond)}},
			Selections: []logs_core.GroupSelectionDTO{{Where: "w0 > 0", Limit: len(checked)}},
		})
		if err != nil {
			return nil, err
		}
		for _, row := range weekCounts.Selections[0].Rows {
			before[row.Key] = row.Counts[0]
		}
	}
	var added, returned []string
	for _, hash := range candidates {
		if before[hash] == 0 {
			added = append(added, hash)
		} else if compared.change(current[hash], 0, before[hash]) == logs_core.PatternChangeSpike {
			returned = append(returned, hash)
		}
	}
	rising = append(rising, returned...)
	extra := func(hash string) float64 {
		return float64(current[hash]) - compared.expected(yesterday[hash], before[hash])
	}
	slices.SortStableFunc(rising, func(a, b string) int { return cmp.Compare(extra(b), extra(a)) })
	if counted.Selections[1].Truncated() {
		c.partial.Store(true)
	}
	dropCount := int(counted.Selections[3].Matched)
	// Regrouped by the current pattern version: neither new nor dropping.
	unchanged := map[string]bool{}
	since, regrouped := logs_core.PatternBaselineRegrouped(from.Add(-week))
	if regrouped {
		keptAdded, keptFalling, err := s.withoutRegroupedPatterns(ctx, projectID, request.Query, added, falling,
			from, end, compared.window)
		if err != nil {
			return nil, err
		}
		for _, hash := range append(append([]string{}, added...), falling...) {
			unchanged[hash] = !slices.Contains(keptAdded, hash) && !slices.Contains(keptFalling, hash)
		}
		added, falling, dropCount = keptAdded, keptFalling, len(keptFalling)
	}

	response := &logs_core.PatternTrendsResponseDTO{
		BucketMs: request.BucketMs, Patterns: []logs_core.PatternTrendDTO{},
		Total: counted.Totals[0], Distinct: int(counted.Selections[0].Matched),
		NewCount: len(added), SpikeCount: int(counted.Selections[2].Matched) + len(returned),
		DropCount: dropCount, NotEnoughHistory: !compared.enoughHistory,
		ComparedFrom: compared.window.From, ComparedTo: compared.window.To.Add(time.Nanosecond),
	}
	if regrouped {
		response.PatternVersionSince = &since
	}
	for start := from.Truncate(bucket); start.Before(to); start = start.Add(bucket) {
		response.Buckets = append(response.Buckets, start)
	}
	listed := []string{}
	seen := map[string]bool{}
	for _, group := range [][]string{top, added, rising, falling} {
		for _, hash := range group[:min(len(group), request.Limit)] {
			if !seen[hash] && len(listed) < trendMaxListed {
				seen[hash] = true
				listed = append(listed, hash)
			}
		}
	}
	changes := map[string]string{}
	for _, hash := range listed {
		if !unchanged[hash] {
			changes[hash] = compared.change(current[hash], yesterday[hash], before[hash])
			if changes[hash] == logs_core.PatternChangeDrop && c.incomplete.Load() {
				changes[hash] = ""
			}
		}
	}
	if len(listed) == 0 {
		response.Other = make([]int64, len(response.Buckets))
		response.Partial, response.Incomplete = c.partial.Load(), c.incomplete.Load()
		return response, nil
	}

	var present, absent []string
	for _, hash := range listed {
		if current[hash] > 0 {
			present = append(present, hash)
		} else {
			absent = append(absent, hash)
		}
	}
	var mu sync.Mutex
	meta := map[string]*patternMeta{}
	samples := map[string]logs_core.PatternSampleDTO{}
	describe := func(hashes []string, from, to time.Time) error {
		if len(hashes) == 0 {
			return nil
		}
		rows, err := c.top(andQuery(request.Query, inCondition(hashField, hashes)),
			logs_core.JoinGroupFields(hashField, "level", "service_name"), from, to, insightGroupLimit)
		if err != nil {
			return err
		}
		named := map[string]bool{}
		for _, row := range rows {
			if parts := logs_core.SplitGroupKey(row.Key, 3); parts[2] != "" {
				named[parts[0]] = true
			}
		}
		unnamed := slices.DeleteFunc(slices.Clone(hashes), func(hash string) bool { return named[hash] })
		var found map[string]logs_core.PatternSampleDTO
		var workloads []logs_core.GroupCountsDTO
		reads, _ := errgroup.WithContext(ctx)
		reads.Go(func() (err error) {
			found, err = c.samples(&logs_core.PatternSamplesRequestDTO{
				Query: request.Query, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}, Hashes: hashes,
			})
			return err
		})
		if len(unnamed) > 0 {
			// Only per-minute counts have the pod: a day of them at most.
			dayBefore := maxTime(from, to.Add(-day))
			reads.Go(func() (err error) {
				workloads, err = c.top(andQuery(request.Query, inCondition(hashField, unnamed)),
					logs_core.JoinGroupFields(hashField, logs_core.WorkloadField), dayBefore, to, insightGroupLimit)
				return err
			})
		}
		if err := reads.Wait(); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		for _, row := range rows {
			parts, count := logs_core.SplitGroupKey(row.Key, 3), row.Counts[0]
			entry := meta[parts[0]]
			if entry == nil {
				entry = &patternMeta{
					levels: map[string]int64{}, services: map[string]int64{}, workloads: map[string]int64{},
				}
				meta[parts[0]] = entry
			}
			entry.levels[parts[1]] += count
			if parts[2] != "" {
				entry.services[parts[2]] += count
			}
		}
		for _, row := range workloads {
			parts := logs_core.SplitGroupKey(row.Key, 2)
			if entry := meta[parts[0]]; entry != nil && parts[1] != "" {
				entry.workloads[parts[1]] += row.Counts[0]
			}
		}
		for hash, sample := range found {
			samples[hash] = sample
		}
		return nil
	}
	// The listed patterns' series and descriptions are independent reads.
	var series map[string]map[int64]int64
	reads, _ := errgroup.WithContext(ctx)
	reads.Go(func() (err error) {
		series, err = c.series(andQuery(request.Query, inCondition(hashField, listed)), hashField, from, end, bucket)
		return err
	})
	reads.Go(func() error { return describe(present, from, end) })
	reads.Go(func() error { return describe(absent, compared.window.From, compared.window.To) })
	if err := reads.Wait(); err != nil {
		return nil, err
	}
	if err := totalsRead.Wait(); err != nil {
		return nil, err
	}
	bucketIndex := map[int64]int{}
	for i, start := range response.Buckets {
		bucketIndex[start.UnixMilli()] = i
	}
	response.Other = make([]int64, len(response.Buckets))
	for at, count := range totals[""] {
		if i, ok := bucketIndex[at]; ok {
			response.Other[i] += count
		}
	}

	for _, hash := range listed {
		trend := logs_core.PatternTrendDTO{
			Hash: hash, Count: current[hash], Yesterday: yesterday[hash], PreviousWeek: before[hash],
			Expected: compared.expected(yesterday[hash], before[hash]),
			Change:   changes[hash], Series: make([]int64, len(response.Buckets)), Services: []string{},
		}
		for at, count := range series[hash] {
			if i, ok := bucketIndex[at]; ok {
				trend.Series[i] += count
				response.Other[i] -= count
			}
		}
		if sample, ok := samples[hash]; ok {
			trend.Pattern, trend.Sample, trend.Level = sample.Pattern, sample.Sample, sample.Level
		}
		if entry := meta[hash]; entry != nil {
			if level := topKeys(entry.levels, 1); len(level) > 0 {
				trend.Level = level[0]
			}
			trend.Services = topKeys(entry.services, trendMaxService)
			trend.Workloads = topKeys(entry.workloads, trendMaxService)
		}
		response.Patterns = append(response.Patterns, trend)
	}
	for i := range response.Other {
		response.Other[i] = max(response.Other[i], 0)
	}
	response.Partial, response.Incomplete = c.partial.Load(), c.incomplete.Load()
	return response, nil
}

type patternMeta struct {
	levels, services, workloads map[string]int64
}

// withoutRegroupedPatterns drops, when the comparison reaches back before the
// current pattern version, the new patterns it regrouped (told by
// PatternHistoryOf, or by any other hash of their line in [from, end] when
// that can't be) and the dropping ones it retired (described from the compared
// window: their logs now have another hash).
func (s *LogQueryService) withoutRegroupedPatterns(
	ctx context.Context, projectID uuid.UUID, query *logs_core.QueryNode, added, falling []string, from, end time.Time,
	compared logs_core.CountWindowDTO,
) ([]string, []string, error) {
	samplesOf := func(hashes []string, from, to time.Time) (map[string]logs_core.PatternSampleDTO, error) {
		if len(hashes) == 0 {
			return nil, nil
		}
		return logs_core.GetLogCoreRepository().ExecutePatternSamples(ctx, projectID,
			&logs_core.PatternSamplesRequestDTO{
				Query: query, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}, Hashes: hashes,
			})
	}
	before, err := samplesOf(falling, compared.From, compared.To)
	if err != nil {
		return nil, nil, err
	}
	falling = slices.DeleteFunc(slices.Clone(falling), func(hash string) bool {
		sample, ok := before[hash]
		return ok && logs_core.PatternHash(sample.Sample) != hash
	})
	if len(added) == 0 {
		return added, falling, nil
	}
	if _, inRange := logs_core.PatternBaselineRegrouped(from); !inRange {
		history, err := logs_core.PatternHistoryOf(ctx, logs_core.GetLogCoreRepository(), projectID,
			&logs_core.PatternHistoryRequest{
				Query: query, Added: added, Current: logs_core.CountWindowDTO{From: from, To: end},
				Baseline:   logs_core.CountWindowDTO{From: from.Add(-week), To: from.Add(-time.Nanosecond)},
				ScanBudget: config.GetEnv().QueryMaxScanBytes,
			})
		if err == nil {
			added = slices.DeleteFunc(slices.Clone(added), func(hash string) bool { return !history.New[hash] })
			return added, falling, nil
		}
		s.logger.Debug("failed to tell regrouped patterns apart", slog.String("error", err.Error()))
	}
	current, err := samplesOf(added, from, end)
	if err != nil {
		return nil, nil, err
	}
	added = slices.DeleteFunc(slices.Clone(added), func(hash string) bool {
		sample, ok := current[hash]
		return ok && logs_core.PatternRegrouped(sample.Sample, from.Add(-week))
	})
	return added, falling, nil
}

func (s *LogQueryService) healthMap(
	ctx context.Context, projectID uuid.UUID, request *logs_core.HealthMapRequestDTO,
) (*logs_core.HealthMapResponseDTO, error) {
	from, to := *request.TimeRange.From, *request.TimeRange.To
	end := to.Add(-time.Nanosecond)
	var fields []string
	var place func(values []string) (group, tile string)
	unknown := func(value, fallback string) string {
		if value == "" {
			return fallback
		}
		return value
	}
	switch request.GroupBy {
	case logs_core.HealthMapByKubernetes:
		// Pods are grouped into workloads in SQL (WorkloadOfPod there).
		fields = []string{"k8s_namespace_name", logs_core.WorkloadField, "service_name"}
		place = func(values []string) (string, string) {
			tile := unknown(values[2], "(unknown)")
			if values[1] != "" {
				tile = values[1]
			}
			return unknown(values[0], "(outside Kubernetes)"), tile
		}
	case logs_core.HealthMapByHost:
		fields = []string{"host_name", "service_name"}
		place = func(values []string) (string, string) {
			return unknown(values[0], "(no host)"), unknown(values[1], "(unknown)")
		}
	default:
		fields = []string{"service_name"}
		place = func(values []string) (string, string) {
			return "all services", unknown(values[0], "(unknown)")
		}
	}

	// Lines, error lines and warning lines in the range, and lines 24 h
	// earlier, per key - the most lines first, at most healthMaxGroups.
	c := s.newCounter(ctx, projectID)
	defer s.logSlowInsight("health map", c)
	counted, err := c.count(&logs_core.GroupWindowsRequestDTO{
		Query: request.Query, GroupField: logs_core.JoinGroupFields(fields...),
		Windows: []logs_core.CountWindowDTO{
			{From: from, To: end},
			{From: from, To: end, Levels: mapKeys(errorLevels)},
			{From: from, To: end, Levels: mapKeys(warnLevels)},
			{From: from.Add(-day), To: end.Add(-day)},
		},
		Selections: []logs_core.GroupSelectionDTO{{Where: "w0 > 0", Limit: healthMaxGroups}},
	})
	if err != nil {
		return nil, err
	}
	grouped := counted.Selections[0]

	type tileKey struct{ group, tile string }
	tiles := map[tileKey]*logs_core.HealthTileDTO{}
	for _, row := range grouped.Rows {
		group, name := place(logs_core.SplitGroupKey(row.Key, len(fields)))
		key := tileKey{group, name}
		if tiles[key] == nil {
			tiles[key] = &logs_core.HealthTileDTO{Name: name}
		}
		tile := tiles[key]
		tile.Total += row.Counts[0]
		tile.Errors += row.Counts[1]
		tile.Warnings += row.Counts[2]
		tile.Previous += row.Counts[3]
	}

	keys := make([]tileKey, 0, len(tiles))
	for key := range tiles {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if tiles[keys[i]].Total != tiles[keys[j]].Total {
			return tiles[keys[i]].Total > tiles[keys[j]].Total
		}
		if keys[i].group != keys[j].group {
			return keys[i].group < keys[j].group
		}
		return keys[i].tile < keys[j].tile
	})
	response := &logs_core.HealthMapResponseDTO{GroupBy: request.GroupBy, Groups: []logs_core.HealthGroupDTO{}}
	if len(keys) > healthMaxTiles {
		response.HiddenTiles = len(keys) - healthMaxTiles
		keys = keys[:healthMaxTiles]
	}
	if grouped.Truncated() {
		// Each key left out is about one tile (a workload's services split it).
		response.HiddenTiles += int(grouped.Matched) - len(grouped.Rows)
		c.partial.Store(true)
	}
	groupIndex := map[string]int{}
	for _, key := range keys {
		i, ok := groupIndex[key.group]
		if !ok {
			i = len(response.Groups)
			groupIndex[key.group] = i
			response.Groups = append(response.Groups, logs_core.HealthGroupDTO{
				Name: key.group, Tiles: []logs_core.HealthTileDTO{},
			})
		}
		response.Groups[i].Total += tiles[key].Total
		response.Groups[i].Tiles = append(response.Groups[i].Tiles, *tiles[key])
	}
	sort.SliceStable(response.Groups, func(i, j int) bool {
		return response.Groups[i].Total > response.Groups[j].Total
	})
	response.Partial, response.Incomplete = c.partial.Load(), c.incomplete.Load()
	return response, nil
}

// beginInsight takes a concurrency slot (release frees it), checks access
// and validates the query and ranges: each needs From and To and at most
// insightMaxRange between them.
func (s *LogQueryService) beginInsight(
	ctx context.Context,
	projectID uuid.UUID,
	user *users_models.User,
	query *logs_core.QueryNode,
	ranges ...*logs_core.TimeRangeDTO,
) (func(), error) {
	invalid := func(message string) error {
		return &ValidationError{Code: logs_core.ErrorInvalidQueryStructure, Message: message}
	}
	for _, timeRange := range ranges {
		if err := s.validateTimeRange(timeRange); err != nil {
			return nil, err
		}
		if timeRange.From == nil {
			return nil, invalid("timeRange.from is required")
		}
		if timeRange.To.Sub(*timeRange.From) > insightMaxRange {
			return nil, invalid("the time range can be at most 31 days")
		}
	}
	release, err := s.querySlot(ctx, user.ID, projectID)
	if err != nil {
		return nil, err
	}
	decision, err := authz.Authorize(ctx, user, authz.ProjectRead, authz.Project(projectID))
	if err != nil {
		release()
		return nil, fmt.Errorf("failed to verify project access: %w", err)
	}
	if !decision.Allowed {
		release()
		return nil, errors.New("insufficient permissions to query project logs")
	}
	if err := s.queryValidator.ValidateQuery(query); err != nil {
		release()
		return nil, fmt.Errorf("invalid query structure: %w", err)
	}
	return release, nil
}

func (s *LogQueryService) newCounter(ctx context.Context, projectID uuid.UUID) *counter {
	return &counter{
		ctx: ctx, projectID: projectID, budget: config.GetEnv().QueryMaxScanBytes, started: time.Now().UTC(),
	}
}

// count runs a grouped count under the insight's scan budget.
func (c *counter) count(request *logs_core.GroupWindowsRequestDTO) (*logs_core.GroupWindowsResponseDTO, error) {
	request.ScanBudget = c.budget
	defer c.timed("count "+cmp.Or(request.GroupField, "total"), windowsSpan(request.Windows), time.Now().UTC())
	response, err := logs_core.GetLogCoreRepository().ExecuteGroupWindows(c.ctx, c.projectID, request)
	if err == nil && response.Incomplete {
		c.incomplete.Store(true)
	}
	return response, err
}

// samples is each of request's patterns' newest line.
func (c *counter) samples(
	request *logs_core.PatternSamplesRequestDTO,
) (map[string]logs_core.PatternSampleDTO, error) {
	span := request.TimeRange.To.Sub(*request.TimeRange.From)
	defer c.timed(fmt.Sprintf("samples of %d", len(request.Hashes)), span, time.Now().UTC())
	return logs_core.GetLogCoreRepository().ExecutePatternSamples(c.ctx, c.projectID, request)
}

// top is the at most limit keys of groupField with the most lines matching
// filter in [from, to], most first (ties by key); leaving any out marks the
// insight partial.
func (c *counter) top(
	filter *logs_core.QueryNode, groupField string, from, to time.Time, limit int,
) ([]logs_core.GroupCountsDTO, error) {
	counted, err := c.count(&logs_core.GroupWindowsRequestDTO{
		Query: filter, GroupField: groupField, Windows: []logs_core.CountWindowDTO{{From: from, To: to}},
		Selections: []logs_core.GroupSelectionDTO{{Where: "w0 > 0", Limit: limit}},
	})
	if err != nil {
		return nil, err
	}
	if counted.Selections[0].Truncated() {
		c.partial.Store(true)
	}
	return counted.Selections[0].Rows, nil
}

// series is the lines matching filter in [from, to] per group key and
// bucket start (Unix ms); bucket is whole minutes.
func (c *counter) series(
	filter *logs_core.QueryNode, groupField string, from, to time.Time, bucket time.Duration,
) (map[string]map[int64]int64, error) {
	defer c.timed("series "+cmp.Or(groupField, "total"), to.Sub(from), time.Now().UTC())
	response, err := logs_core.GetLogCoreRepository().ExecuteAggregation(c.ctx, c.projectID,
		&logs_core.AggregationRequestDTO{
			Query: filter, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to},
			GroupField: groupField, BucketMs: bucket.Milliseconds(), Limit: insightGroupLimit,
			ScanBudget: c.budget,
		})
	if err != nil {
		return nil, err
	}
	if len(response.Buckets) >= insightGroupLimit {
		c.partial.Store(true)
	}
	series := map[string]map[int64]int64{}
	for _, bucket := range response.Buckets {
		if series[bucket.GroupKey] == nil {
			series[bucket.GroupKey] = map[int64]int64{}
		}
		at := int64(0)
		if bucket.Timestamp != nil {
			at = bucket.Timestamp.UnixMilli()
		}
		series[bucket.GroupKey][at] += bucket.Count
	}
	return series, nil
}

// cachedInsight is compute's answer, cached for insightCacheTTL under key.
func cachedInsight[T any](
	ctx context.Context, s *LogQueryService, key string, compute func() (*T, error),
) (*T, error) {
	if s.cache != nil {
		if cached, err := s.cache.Do(ctx, s.cache.B().Get().Key(key).Build()).AsBytes(); err == nil {
			var response T
			if json.Unmarshal(cached, &response) == nil {
				return &response, nil
			}
		}
	}
	flight := insightFlights.DoChan(key, func() (any, error) {
		response, err := compute()
		if err != nil || s.cache == nil {
			return response, err
		}
		ttl := insightCacheTTL
		if partly, ok := any(response).(interface{ MissesLogs() bool }); ok && partly.MissesLogs() {
			ttl = insightIncompleteTTL
		}
		if encoded, err := json.Marshal(response); err == nil {
			if err := s.cache.Do(ctx, s.cache.B().Set().Key(key).Value(string(encoded)).
				Ex(ttl).Build()).Error(); err != nil {
				s.logger.Warn("failed to cache log insight", slog.String("error", err.Error()))
			}
		}
		return response, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-flight:
		// The computing caller left (its context ended): this one, still
		// here, computes on its own.
		if result.Err != nil && ctx.Err() == nil &&
			(errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, context.DeadlineExceeded)) {
			return compute()
		}
		if result.Err != nil {
			return nil, result.Err
		}
		response, _ := result.Val.(*T)
		return response, nil
	}
}

func insightKey(kind string, projectID uuid.UUID, request any) string {
	encoded, _ := json.Marshal(request)
	sum := sha256.Sum256(encoded)
	return insightCacheKeyPrefix + kind + ":" + projectID.String() + ":" + hex.EncodeToString(sum[:])
}

// wholeMinuteRange is a range cut to whole minutes ([from's minute, to's
// minute)), at least one minute long.
func wholeMinuteRange(timeRange *logs_core.TimeRangeDTO) (time.Time, time.Time) {
	from := timeRange.From.UTC().Truncate(time.Minute)
	to := timeRange.To.UTC().Truncate(time.Minute)
	if !to.After(from) {
		to = from.Add(time.Minute)
	}
	return from, to
}

// trendBucket is requested rounded up to whole minutes, or the smallest
// choice giving at most trendMaxBuckets over span; never more buckets.
func trendBucket(requestedMs int64, span time.Duration) time.Duration {
	requested := time.Duration(requestedMs) * time.Millisecond
	if requested > 0 {
		requested = (requested + time.Minute - 1).Truncate(time.Minute)
		if span/requested <= trendMaxBuckets {
			return requested
		}
	}
	for _, choice := range trendBucketChoices {
		if span/choice <= trendMaxBuckets {
			return choice
		}
	}
	return trendBucketChoices[len(trendBucketChoices)-1]
}

// trendComparison is what the Patterns tab holds a range against: an earlier
// window, and for a pattern without a line there the 7 days before the range.
type trendComparison struct {
	window        logs_core.CountWindowDTO
	spikes, drops logs_core.PatternComparison
	returned      logs_core.PatternComparison
	// returnedKnown: the 7 days hold enough of returned's patterns.
	returnedKnown bool
	enoughHistory bool
}

// compareTrends picks the window [from, end] is compared with: the same time
// whole days earlier, the nearest that doesn't overlap it. For a range over 7
// days, or when the project's first log is too late for that, it is the 7 days
// before the range, scaled to its length.
func compareTrends(from, end, first time.Time) trendComparison {
	current := logs_core.CountWindowDTO{From: from, To: end}
	before := logs_core.CountWindowDTO{From: from.Add(-week), To: from.Add(-time.Nanosecond)}
	shift := (end.Sub(from) + day - 1).Truncate(day)
	compared := trendComparison{window: logs_core.CountWindowDTO{From: from.Add(-shift), To: end.Add(-shift)}}
	scale, ok := 1.0, false
	if shift <= week {
		scale, ok = logs_core.BaselineScale(current, compared.window, first)
	}
	if !ok {
		compared.window = before
		scale, ok = logs_core.BaselineScale(current, before, first)
	}
	compared.enoughHistory = ok
	compared.drops = logs_core.PatternComparison{Scale: scale, MinCount: trendMinCount}
	compared.spikes = compared.drops

	// A pattern the current version regrouped has lines only since then, so
	// they are held against that part of the time.
	since, regrouped := logs_core.PatternBaselineRegrouped(before.From)
	if regrouped && since.After(first) {
		first = since
		if since.After(compared.window.From) && since.Before(compared.window.To) {
			compared.spikes.Scale = float64(end.Sub(from)) / float64(compared.window.To.Sub(since))
		}
	}
	compared.returned = logs_core.PatternComparison{MinCount: trendMinCount}
	compared.returned.Scale, compared.returnedKnown = logs_core.BaselineScale(current, before, first)
	return compared
}

// expected is the lines a pattern would have if nothing had changed.
func (c trendComparison) expected(earlier, before int64) float64 {
	switch {
	case !c.enoughHistory:
		return 0
	case earlier > 0:
		return c.drops.Expected(earlier)
	case c.returnedKnown:
		return c.returned.Expected(before)
	}
	return 0
}

func (c trendComparison) change(current, earlier, before int64) string {
	switch {
	case !c.enoughHistory:
	case before == 0 && earlier == 0:
		if current >= trendMinCount {
			return logs_core.PatternChangeNew
		}
	case earlier > 0 && c.spikes.Spiked(current, earlier),
		earlier == 0 && c.returnedKnown && c.returned.Spiked(current, before):
		return logs_core.PatternChangeSpike
	case earlier > 0 && c.drops.Dropped(current, earlier):
		return logs_core.PatternChangeDrop
	}
	return ""
}

func andQuery(nodes ...*logs_core.QueryNode) *logs_core.QueryNode {
	children := []logs_core.QueryNode{}
	for _, node := range nodes {
		if node != nil {
			children = append(children, *node)
		}
	}
	switch len(children) {
	case 0:
		return nil
	case 1:
		return &children[0]
	}
	return &logs_core.QueryNode{
		Type:  logs_core.QueryNodeTypeLogical,
		Logic: &logs_core.LogicalNode{Operator: logs_core.LogicalOperatorAnd, Children: children},
	}
}

func inCondition(field string, values []string) *logs_core.QueryNode {
	list := make([]any, len(values))
	for i, value := range values {
		list[i] = value
	}
	return &logs_core.QueryNode{
		Type: logs_core.QueryNodeTypeCondition,
		Condition: &logs_core.ConditionNode{
			Field: field, Operator: logs_core.ConditionOperatorIn, Value: list,
		},
	}
}

// unique is lists' values, each once, in order.
func unique(lists ...[]string) []string {
	seen := map[string]bool{}
	var values []string
	for _, list := range lists {
		for _, value := range list {
			if !seen[value] {
				seen[value] = true
				values = append(values, value)
			}
		}
	}
	return values
}

// mapKeys is set's keys, sorted.
func mapKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// topKeys is counts' n biggest keys, most first, ties by key.
func topKeys(counts map[string]int64, n int) []string {
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] != counts[keys[j]] {
			return counts[keys[i]] > counts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys[:min(len(keys), n)]
}

func clampInt(value, fallback, maximum int) int {
	if value <= 0 {
		return fallback
	}
	return min(value, maximum)
}

// newDayCounts allocates the fixed maximum and slices it, so the request never sizes an
// allocation; volume has already bounded days to 1..volumeMaxDays.

func (c *counter) timed(name string, span time.Duration, started time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.steps = append(c.steps, fmt.Sprintf("%s over %s: %s",
		name, span.Round(time.Minute), time.Since(started).Round(10*time.Millisecond)))
}

func (s *LogQueryService) logSlowInsight(kind string, c *counter) {
	if took := time.Since(c.started); took >= insightSlowLog {
		s.logger.Info("Slow log insight", slog.String("insight", kind),
			slog.String("projectId", c.projectID.String()), slog.Duration("duration", took.Round(time.Millisecond)),
			slog.String("steps", strings.Join(c.steps, "; ")))
	}
}

// windowsSpan is the time from the earliest window's start to the latest's end.
func windowsSpan(windows []logs_core.CountWindowDTO) time.Duration {
	if len(windows) == 0 {
		return 0
	}
	from, to := windows[0].From, windows[0].To
	for _, window := range windows[1:] {
		from = minTime(from, window.From)
		if window.To.After(to) {
			to = window.To
		}
	}
	return to.Sub(from)
}

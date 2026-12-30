package logs_querying

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	logs_core "obzly/internal/features/logs/core"
	projects_models "obzly/internal/features/projects/models"
	projects_services "obzly/internal/features/projects/services"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

const (
	volumeDefaultDays = 14
	volumeMaxDays     = 31
	// volumeChartServices are series of their own in the chart, of the
	// volumeTopServices listed.
	volumeChartServices = 6
	volumeTopServices   = 50
	// volumeReadDays: today, the last 7 full days and the 7 before them.
	volumeReadDays = 15

	// volumeNoisyDays: a noisy pattern's last 24 hours are held against the
	// days before them, this many in all.
	volumeNoisyDays = 7
	// volumeNoisyPatterns are listed for their lines and as many for their
	// size, picked among the volumeNoisyRanked with most lines.
	volumeNoisyPatterns = 10
	volumeNoisyRanked   = 50
	volumeNoisyStopped  = 3

	// A line's size comes from about volumeSizedLines recent lines: the counts
	// have no sizes, and reading every line's text would take minutes.
	volumeSizedLines  = 200_000
	volumeSizedGroups = 5_000
)

func (s *LogQueryService) volume(
	ctx context.Context, projectID uuid.UUID, days int, now time.Time,
) (*logs_core.VolumeResponseDTO, error) {
	// The caller clamps already; bound it here too, where the slices are sized.
	if days < 1 || days > volumeMaxDays {
		days = volumeDefaultDays
	}
	c := s.newCounter(ctx, projectID)
	defer s.logSlowInsight("volume", c)
	today := now.Truncate(day)
	weekAgo := now.Add(-volumeNoisyDays * day)
	response := &logs_core.VolumeResponseDTO{
		Services: []logs_core.VolumeSeriesDTO{}, TopServices: []logs_core.VolumeServiceDTO{},
		Levels: []logs_core.VolumeCountDTO{}, Noisy: []logs_core.NoisyPatternDTO{},
	}
	// One window per day: the biggest services' days, and every line's. The
	// first ones are only read for the services' change.
	readDays := max(days, volumeReadDays)
	start := today.Add(-time.Duration(readDays-1) * day)
	windows := make([]logs_core.CountWindowDTO, 0, volumeMaxDays)
	sums := make([]string, 0, volumeMaxDays)
	for i := range readDays {
		at := start.Add(time.Duration(i) * day)
		windows = append(windows, logs_core.CountWindowDTO{From: at, To: minTime(at.Add(day-time.Nanosecond), now)})
		if i >= readDays-days {
			response.Days = append(response.Days, at)
			sums = append(sums, "w"+strconv.Itoa(i))
		}
	}
	// The five reads are independent: run together, the tab waits for the
	// slowest, not their sum.
	var perService, soFar, noisy *logs_core.GroupWindowsResponseDTO
	var levels []logs_core.GroupCountsDTO
	var stats *logs_core.LogsStatsDTO
	reads, _ := errgroup.WithContext(ctx)
	reads.Go(func() (err error) {
		perService, err = c.count(&logs_core.GroupWindowsRequestDTO{
			GroupField: logs_core.SourceField, Windows: windows,
			Selections: []logs_core.GroupSelectionDTO{{
				Where: strings.Join(sums, " + ") + " > 0", OrderBy: strings.Join(sums, " + ") + " DESC",
				Limit: volumeTopServices,
			}},
		})
		return err
	})
	reads.Go(func() (err error) {
		levels, err = c.top(nil, "level", weekAgo, now, insightGroupLimit)
		return err
	})
	reads.Go(func() (err error) {
		soFar, err = c.count(&logs_core.GroupWindowsRequestDTO{Windows: []logs_core.CountWindowDTO{
			{From: today, To: now.Add(-time.Nanosecond)},
			{From: today.Add(-day), To: now.Add(-day - time.Nanosecond)},
		}})
		return err
	})
	reads.Go(func() (err error) {
		stats, err = logs_core.GetLogCoreRepository().GetProjectLogStats(projectID)
		if err != nil {
			return fmt.Errorf("failed to read log stats: %w", err)
		}
		return nil
	})
	reads.Go(func() (err error) {
		noisy, err = c.count(&logs_core.GroupWindowsRequestDTO{
			GroupField: logs_core.JoinGroupFields(logs_core.PatternHashField, "service_name", "level"),
			Windows: []logs_core.CountWindowDTO{
				{From: now.Add(-day), To: now}, {From: weekAgo, To: now.Add(-day - time.Nanosecond)},
			},
			Selections: []logs_core.GroupSelectionDTO{
				{Where: "length(split_part(key, chr(31), 1)) > 0 AND w0 > 0", Limit: volumeNoisyRanked},
				{
					Where:   "length(split_part(key, chr(31), 1)) > 0 AND w0 = 0",
					OrderBy: "w1 DESC", Limit: volumeNoisyStopped,
				},
			},
		})
		return err
	})
	if err := reads.Wait(); err != nil {
		return nil, err
	}
	if stats != nil && stats.TotalLogs > 0 {
		response.StoredBytes = int64(stats.TotalSizeMB * 1024 * 1024)
		response.BytesPerLine = stats.TotalSizeMB * 1024 * 1024 / float64(stats.TotalLogs)
		response.RawBytesPerLine = stats.RawSizeMB * 1024 * 1024 / float64(stats.TotalLogs)
		oldest := stats.OldestLogTime.UTC()
		response.OldestStored = &oldest
	}
	for _, level := range levels {
		response.Levels = append(response.Levels, logs_core.VolumeCountDTO{Name: level.Key, Count: level.Counts[0]})
	}
	response.Today, response.YesterdaySoFar = soFar.Totals[0], soFar.Totals[1]

	var ranked []logs_core.NoisyPatternDTO
	var sizes *lineSizes
	details, _ := errgroup.WithContext(ctx)
	details.Go(func() error {
		sizes = s.lineSizes(c, response, noisy.Totals[0], now)
		return nil
	})
	details.Go(func() (err error) {
		ranked, err = noisyPatterns(c, noisy, response.OldestStored, now)
		return err
	})
	if err := details.Wait(); err != nil {
		return nil, err
	}
	addServices(response, perService, sizes, today, readDays-days)
	response.Noisy = pickNoisy(ranked, sizes)

	hashes := make([]string, 0, len(response.Noisy))
	for _, pattern := range response.Noisy {
		if !slices.Contains(hashes, pattern.Hash) {
			hashes = append(hashes, pattern.Hash)
		}
	}
	if len(hashes) > 0 {
		samples, err := c.samples(&logs_core.PatternSamplesRequestDTO{
			TimeRange: &logs_core.TimeRangeDTO{From: &weekAgo, To: &now}, Hashes: hashes,
		})
		if err != nil {
			return nil, err
		}
		for i := range response.Noisy {
			pattern := &response.Noisy[i]
			pattern.Hashes = []string{pattern.Hash}
			sample, ok := samples[pattern.Hash]
			if !ok {
				continue
			}
			pattern.Pattern, pattern.Sample = sample.Pattern, sample.Sample
			for _, hash := range logs_core.PatternHashes(sample.Sample) {
				if hash != pattern.Hash {
					pattern.Hashes = append(pattern.Hashes, hash)
				}
			}
		}
	}
	response.Partial, response.Incomplete = c.partial.Load(), c.incomplete.Load()
	return response, nil
}

// addServices fills the chart's services per day and the services table from
// perService, whose first extraDays windows are before the response's days.
func addServices(
	response *logs_core.VolumeResponseDTO, perService *logs_core.GroupWindowsResponseDTO, sizes *lineSizes,
	today time.Time, extraDays int,
) {
	other := logs_core.VolumeSeriesDTO{
		VolumeSourceDTO: logs_core.VolumeSourceDTO{Name: "other"},
		Counts:          newDayCounts(len(response.Days)), Other: true,
	}
	copy(other.Counts, perService.Totals[extraDays:])
	for _, count := range other.Counts {
		other.Total += count
	}
	// The last 7 full days end where today starts, the last window.
	last := len(perService.Totals) - 1
	comparable := response.OldestStored != nil && !response.OldestStored.After(today.Add(-2*week))
	inChart := map[string]bool{}
	services := perService.Selections[0]
	for i, service := range services.Rows {
		name, workload := logs_core.SourceName(service.Key)
		source := logs_core.VolumeSourceDTO{
			Name: name, Workload: workload, Source: service.Key, BytesPerLine: sizes.ofSource(service.Key),
		}
		row := logs_core.VolumeServiceDTO{VolumeSourceDTO: source, Last7Days: sumCounts(service.Counts[last-7 : last])}
		if comparable {
			row.Previous7Days = new(sumCounts(service.Counts[last-14 : last-7]))
		}
		row.Total = sumCounts(service.Counts[extraDays:])
		response.TopServices = append(response.TopServices, row)
		if i >= volumeChartServices {
			continue
		}
		inChart[service.Key] = true
		series := logs_core.VolumeSeriesDTO{
			VolumeSourceDTO: source, Counts: newDayCounts(len(response.Days)), Total: row.Total,
		}
		copy(series.Counts, service.Counts[extraDays:])
		for i, count := range series.Counts {
			other.Counts[i] -= count
		}
		other.Total -= row.Total
		response.Services = append(response.Services, series)
	}
	response.ServiceCount = services.Matched
	if other.Total > 0 {
		other.BytesPerLine = sizes.ofOthers(inChart)
		response.Services = append(response.Services, other)
	}
}

// noisyPatterns are counted's patterns of the last 24 hours, then those that
// stopped. The hourly counts that name patterns have no pod, so lines without
// a service name are split by workload with a second count, only when there
// are any.
func noisyPatterns(
	c *counter, counted *logs_core.GroupWindowsResponseDTO, oldest *time.Time, now time.Time,
) ([]logs_core.NoisyPatternDTO, error) {
	usualDays := usualDaysBefore(oldest, now)
	pattern := func(hash, source, level string, lastDay, before int64) logs_core.NoisyPatternDTO {
		row := logs_core.NoisyPatternDTO{
			Hash: hash, Source: source, Level: level, Count: lastDay + before, PerDay: float64(lastDay),
		}
		if name, workload := logs_core.SourceName(source); workload {
			row.Workload = name
		} else {
			row.Service = name
		}
		if usualDays > 0 {
			row.UsualPerDay = new(float64(before) / usualDays)
		}
		return row
	}
	type patternLevel struct{ hash, level string }
	unnamed := map[patternLevel]logs_core.GroupCountsDTO{}
	var hashes []string
	var ranked []logs_core.NoisyPatternDTO
	for _, row := range counted.Selections[0].Rows {
		parts := logs_core.SplitGroupKey(row.Key, 3)
		if parts[1] == "" {
			unnamed[patternLevel{parts[0], parts[2]}] = row
			if !slices.Contains(hashes, parts[0]) {
				hashes = append(hashes, parts[0])
			}
			continue
		}
		ranked = append(ranked, pattern(parts[0], parts[1], parts[2], row.Counts[0], row.Counts[1]))
	}
	if len(hashes) > 0 {
		split, err := c.count(&logs_core.GroupWindowsRequestDTO{
			Query:      inCondition(logs_core.PatternHashField, hashes),
			GroupField: logs_core.JoinGroupFields(logs_core.PatternHashField, logs_core.SourceField, "level"),
			Windows:    []logs_core.CountWindowDTO{{From: now.Add(-day), To: now}},
			Selections: []logs_core.GroupSelectionDTO{{Where: "w0 > 0", Limit: insightGroupLimit}},
		})
		if err != nil {
			return nil, err
		}
		for _, row := range split.Selections[0].Rows {
			parts := logs_core.SplitGroupKey(row.Key, 3)
			whole, ok := unnamed[patternLevel{parts[0], parts[2]}]
			if !ok ||
				(!strings.HasPrefix(parts[1], logs_core.WorkloadSourcePrefix) && parts[1] != logs_core.NoServiceSource) {
				continue
			}
			share := min(float64(row.Counts[0])/float64(whole.Counts[0]), 1)
			ranked = append(ranked, pattern(parts[0], parts[1], parts[2], row.Counts[0],
				int64(math.Round(share*float64(whole.Counts[1])))))
		}
	}
	slices.SortStableFunc(ranked, func(a, b logs_core.NoisyPatternDTO) int { return cmp.Compare(b.PerDay, a.PerDay) })
	ranked = ranked[:min(len(ranked), volumeNoisyRanked)]

	// A pattern that stopped is listed while it would still be among the
	// noisiest, so nobody looks for a saving that is there already.
	least := 0.0
	if len(ranked) >= volumeNoisyPatterns {
		least = ranked[volumeNoisyPatterns-1].PerDay
	}
	if usualDays > 0 {
		for _, row := range counted.Selections[1].Rows {
			parts := logs_core.SplitGroupKey(row.Key, 3)
			if float64(row.Counts[1])/usualDays >= max(least, 1) {
				ranked = append(ranked,
					pattern(parts[0], cmp.Or(parts[1], logs_core.NoServiceSource), parts[2], 0, row.Counts[1]))
			}
		}
	}
	return ranked, nil
}

// usualDaysBefore is how many of the days before the last 24 hours a pattern
// can be held against; 0 when under one is stored, or when the current pattern
// version started since: patterns it regrouped would look new, or stopped.
func usualDaysBefore(oldest *time.Time, now time.Time) float64 {
	if oldest == nil {
		return 0
	}
	if _, regrouped := logs_core.PatternBaselineRegrouped(now.Add(-volumeNoisyDays * day)); regrouped {
		return 0
	}
	stored := now.Add(-day).Sub(*oldest).Hours() / 24
	if stored < 1 {
		return 0
	}
	return min(stored, volumeNoisyDays-1)
}

// pickNoisy lists the patterns with most lines, those that take most storage
// and those that stopped, most lines first.
func pickNoisy(ranked []logs_core.NoisyPatternDTO, sizes *lineSizes) []logs_core.NoisyPatternDTO {
	for i := range ranked {
		ranked[i].BytesPerLine = sizes.ofPattern(ranked[i].Hash, ranked[i].Source, ranked[i].Level)
	}
	bySize := make([]int, len(ranked))
	for i := range bySize {
		bySize[i] = i
	}
	stored := func(i int) float64 { return ranked[i].PerDay * ranked[i].BytesPerLine }
	slices.SortStableFunc(bySize, func(a, b int) int { return cmp.Compare(stored(b), stored(a)) })
	big := bySize[:min(len(bySize), volumeNoisyPatterns)]
	picked := make([]logs_core.NoisyPatternDTO, 0, 2*volumeNoisyPatterns)
	for i, pattern := range ranked {
		if i < volumeNoisyPatterns || pattern.PerDay == 0 || slices.Contains(big, i) {
			picked = append(picked, pattern)
		}
	}
	return picked
}

// lineSizes estimates what a line takes in storage: the raw size of recent
// lines, scaled by how the project's logs compress on average. Repeated lines
// compress better than that, so it is rough.
type lineSizes struct {
	// ratio: stored bytes per raw byte; average: stored bytes per line.
	ratio, average float64
	// bySource and byPattern: lines and raw bytes per key.
	bySource, byPattern map[string][2]int64
}

// lineSizes reads the newest lines of the last 24 hours, about
// volumeSizedLines of them. Without them every line has the average size.
func (s *LogQueryService) lineSizes(
	c *counter, response *logs_core.VolumeResponseDTO, lastDay int64, now time.Time,
) *lineSizes {
	sizes := &lineSizes{
		average: response.BytesPerLine, bySource: map[string][2]int64{}, byPattern: map[string][2]int64{},
	}
	if lastDay == 0 || response.RawBytesPerLine <= 0 {
		return sizes
	}
	sizes.ratio = response.BytesPerLine / response.RawBytesPerLine
	span := time.Duration(min(float64(volumeSizedLines)/float64(lastDay), 1) * float64(day)).Truncate(time.Minute)
	window := logs_core.CountWindowDTO{From: now.Add(-max(span, time.Minute)), To: now}
	bytes := window
	bytes.Bytes = true
	counted, err := c.count(&logs_core.GroupWindowsRequestDTO{
		GroupSets: []string{
			logs_core.SourceField,
			logs_core.JoinGroupFields(logs_core.PatternHashField, logs_core.SourceField, "level"),
		},
		Windows:    []logs_core.CountWindowDTO{window, bytes},
		Selections: []logs_core.GroupSelectionDTO{{Where: "w0 > 0", Limit: volumeSizedGroups}},
	})
	if err != nil {
		s.logger.Warn("failed to read log line sizes", slog.String("error", err.Error()))
		return sizes
	}
	for _, row := range counted.Selections[0].Rows {
		set, key, _ := strings.Cut(row.Key, logs_core.GroupKeySeparator)
		into := sizes.bySource
		if set != "0" {
			into = sizes.byPattern
		}
		into[key] = [2]int64{row.Counts[0], row.Counts[1]}
	}
	return sizes
}

func (l *lineSizes) stored(lines, bytes int64) float64 {
	return float64(bytes) / float64(lines) * l.ratio
}

func (l *lineSizes) ofSource(source string) float64 {
	if size, ok := l.bySource[source]; ok {
		return l.stored(size[0], size[1])
	}
	return l.average
}

func (l *lineSizes) ofPattern(hash, source, level string) float64 {
	if size, ok := l.byPattern[strings.Join([]string{hash, source, level}, logs_core.GroupKeySeparator)]; ok {
		return l.stored(size[0], size[1])
	}
	return l.ofSource(source)
}

// ofOthers is the average line of every source but named.
func (l *lineSizes) ofOthers(named map[string]bool) float64 {
	var lines, bytes int64
	for source, size := range l.bySource {
		if !named[source] {
			lines, bytes = lines+size[0], bytes+size[1]
		}
	}
	if lines == 0 {
		return l.average
	}
	return l.stored(lines, bytes)
}

// logRetentionDays is how long the project's logs are kept, 0 for ever.
func (s *LogQueryService) logRetentionDays(projectID uuid.UUID) (int, error) {
	project, err := s.projectService.GetProjectWithCache(projectID)
	if err != nil {
		return 0, fmt.Errorf("failed to read the project: %w", err)
	}
	policies, err := projects_services.GetRetentionPolicyService().PoliciesFor(projectID)
	if err != nil {
		return 0, err
	}
	return project.EffectiveRetentionDays(policies[projects_models.SignalLogs]), nil
}

func newDayCounts(days int) []int64 {
	return make([]int64, volumeMaxDays)[:days]
}

func sumCounts(counts []int64) int64 {
	var total int64
	for _, count := range counts {
		total += count
	}
	return total
}

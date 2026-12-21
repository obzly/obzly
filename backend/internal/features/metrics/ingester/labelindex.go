package metrics_ingester

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	"obzly/internal/storage"
	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
)

// labelIndexBatch bounds one upsert statement's rows.
const labelIndexBatch = 5000

// nulByte: Postgres text can't hold it.
const nulByte = "\x00"

// Every distinct label value and metric name is a Postgres row, so a sender
// inventing them could grow the shared database without bound. Past these
// caps a project's index only refreshes the rows it has; new ones are left
// out (counted). Label lookups over the samples whose values were left out
// read the series stream instead (recordLabelIndexGap); name lookups may
// miss them. Variables only so tests can lower them.
var (
	maxLabelIndexRowsPerProject = 2_000_000
	maxNameIndexRowsPerProject  = 100_000
)

// indexCountTTL: how long a counted index size is trusted. Counting up to the
// cap (2M rows) on every flush cost more than the upserts.
const indexCountTTL = 5 * time.Minute

// maxIndexCountEntries: past this many cached counts, stale ones are dropped.
const maxIndexCountEntries = 10_000

// indexCounts is each project's index size per table as last counted, plus
// the rows written since (an upper bound: updates count too).
var indexCounts = struct {
	sync.Mutex
	entries map[indexCountKey]*indexCount
}{entries: map[indexCountKey]*indexCount{}}

type indexCountKey struct {
	table     string
	projectID uuid.UUID
}

type indexCount struct {
	rows int64
	at   time.Time
	// exact: nothing was written since the count.
	exact bool
}

type labelKey struct {
	metricName, labelName, labelValue string
}

type seenSpan struct {
	first, last time.Time
}

type nameEntry struct {
	metricType string
	seenSpan
}

// updateLabelIndex records the label values and metric names of one
// project's flushed series in metric_label_index / metric_name_index,
// keeping each one's earliest first and latest last sighting.
func updateLabelIndex(projectID uuid.UUID, series map[uint64]*seriesEntry) error {
	labels := map[labelKey]seenSpan{}
	names := map[string]nameEntry{}
	for _, entry := range series {
		name, ok := names[entry.metricName]
		if !ok || entry.lastSeen.After(name.last) {
			name.metricType = entry.metricType
		}
		names[entry.metricName] = nameEntry{name.metricType, widen(name.seenSpan, ok, entry)}

		var decoded map[string]string
		if entry.labels != "" && entry.labels != "{}" {
			if err := json.Unmarshal([]byte(entry.labels), &decoded); err != nil {
				continue
			}
		}
		for labelName, labelValue := range decoded {
			// Series buffered before NormalizeStringMap dropped NULs.
			key := labelKey{entry.metricName, labelName, strings.ReplaceAll(labelValue, nulByte, "")}
			span, ok := labels[key]
			labels[key] = widen(span, ok, entry)
		}
	}

	skipped, err := upsertLabels(projectID, labels)
	if err != nil || skipped > 0 {
		err = errors.Join(err, recordLabelIndexGap(projectID, labels))
	}
	if err != nil {
		return err
	}
	return upsertNames(projectID, names)
}

func widen(span seenSpan, ok bool, entry *seriesEntry) seenSpan {
	if !ok || entry.firstSeen.Before(span.first) {
		span.first = entry.firstSeen
	}
	if !ok || entry.lastSeen.After(span.last) {
		span.last = entry.lastSeen
	}
	return span
}

// upsertLabels returns how many entries it left out at the cap. A known row
// changes only when its sighting widens by more than LabelIndexLastSeenStep
// (or starts earlier), so a flush doesn't rewrite every active value.
func upsertLabels(projectID uuid.UUID, labels map[labelKey]seenSpan) (int, error) {
	if len(labels) == 0 {
		return 0, nil
	}
	full, err := indexFull("metric_label_index", projectID, maxLabelIndexRowsPerProject)
	if err != nil {
		return 0, err
	}
	step := metrics_core.LabelIndexLastSeenStep.Seconds()
	// Rows in key order: workers flushing the same project lock shared rows
	// in map order otherwise, and deadlock each other.
	keys := make([]labelKey, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b labelKey) int {
		return cmp.Or(cmp.Compare(a.metricName, b.metricName), cmp.Compare(a.labelName, b.labelName),
			cmp.Compare(a.labelValue, b.labelValue))
	})
	var metricNames, labelNames, labelValues []string
	var firsts, lasts []time.Time
	skipped := 0
	flush := func() error {
		if len(metricNames) == 0 {
			return nil
		}
		arrays := []any{
			storage.TextArray(metricNames), storage.TextArray(labelNames), storage.TextArray(labelValues),
			storage.TimeArray(firsts), storage.TimeArray(lasts),
		}
		var err error
		if full {
			var left int64
			err = storage.GetDb().Raw(`
				WITH u AS (
					SELECT * FROM unnest(?::text[], ?::text[], ?::text[], ?::timestamptz[], ?::timestamptz[])
						AS u(metric_name, label_name, label_value, first_seen, last_seen)
				), refreshed AS (
					UPDATE metric_label_index AS m SET
						first_seen = LEAST(m.first_seen, u.first_seen),
						last_seen = GREATEST(m.last_seen, u.last_seen)
					FROM u
					WHERE m.project_id = ? AND m.metric_name = u.metric_name AND m.label_name = u.label_name
						AND m.label_value = u.label_value
						AND (u.first_seen < m.first_seen OR u.last_seen > m.last_seen + make_interval(secs => ?))
				)
				SELECT count(*) FROM u WHERE NOT EXISTS (
					SELECT 1 FROM metric_label_index AS m
					WHERE m.project_id = ? AND m.metric_name = u.metric_name AND m.label_name = u.label_name
						AND m.label_value = u.label_value)`,
				append(arrays, projectID, step, projectID)...,
			).Scan(&left).Error
			skipped += int(left)
		} else {
			result := storage.GetDb().Exec(`
				INSERT INTO metric_label_index (project_id, metric_name, label_name, label_value, first_seen, last_seen)
				SELECT ?, * FROM unnest(?::text[], ?::text[], ?::text[], ?::timestamptz[], ?::timestamptz[])
				ON CONFLICT (project_id, metric_name, label_name, label_value) DO UPDATE SET
					first_seen = LEAST(metric_label_index.first_seen, EXCLUDED.first_seen),
					last_seen = GREATEST(metric_label_index.last_seen, EXCLUDED.last_seen)
				WHERE EXCLUDED.first_seen < metric_label_index.first_seen
					OR EXCLUDED.last_seen > metric_label_index.last_seen + make_interval(secs => ?)`,
				append(append([]any{projectID}, arrays...), step)...,
			)
			err = result.Error
			indexGrew("metric_label_index", projectID, result.RowsAffected)
		}
		metricNames, labelNames, labelValues, firsts, lasts = nil, nil, nil, nil, nil
		if err != nil {
			return fmt.Errorf("failed to update metric label index: %w", err)
		}
		return nil
	}
	defer func() { reportSkipped("metric_label_index", projectID, skipped) }()
	for _, key := range keys {
		span := labels[key]
		metricNames = append(metricNames, key.metricName)
		labelNames = append(labelNames, key.labelName)
		labelValues = append(labelValues, key.labelValue)
		firsts = append(firsts, span.first)
		lasts = append(lasts, span.last)
		if len(metricNames) == labelIndexBatch {
			if err := flush(); err != nil {
				return skipped, err
			}
		}
	}
	err = flush()
	return skipped, err
}

// recordLabelIndexGap widens the project's label index gap to the samples
// behind labels, some of whose values the index lacks.
func recordLabelIndexGap(projectID uuid.UUID, labels map[labelKey]seenSpan) error {
	var span seenSpan
	first := true
	for _, seen := range labels {
		if first || seen.first.Before(span.first) {
			span.first = seen.first
		}
		if first || seen.last.After(span.last) {
			span.last = seen.last
		}
		first = false
	}
	// LEAST and GREATEST skip NULL, so the first gap is the span itself.
	err := storage.GetDb().Exec(`UPDATE metric_series_coverage SET
			label_index_gap_from = LEAST(label_index_gap_from, ?),
			label_index_gap_to = GREATEST(label_index_gap_to, ?)
		WHERE project_id = ?`, span.first, span.last, projectID).Error
	if err != nil {
		return fmt.Errorf("failed to record the metric label index gap: %w", err)
	}
	return nil
}

func upsertNames(projectID uuid.UUID, names map[string]nameEntry) error {
	if len(names) == 0 {
		return nil
	}
	full, err := indexFull("metric_name_index", projectID, maxNameIndexRowsPerProject)
	if err != nil {
		return err
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	slices.Sort(sorted)
	var metricNames, metricTypes []string
	var firsts, lasts []time.Time
	for _, name := range sorted {
		entry := names[name]
		metricNames = append(metricNames, name)
		metricTypes = append(metricTypes, entry.metricType)
		firsts = append(firsts, entry.first)
		lasts = append(lasts, entry.last)
	}
	arrays := []any{
		storage.TextArray(metricNames), storage.TextArray(metricTypes), storage.TimeArray(firsts),
		storage.TimeArray(lasts),
	}
	step := metrics_core.LabelIndexLastSeenStep.Seconds()
	if full {
		var left int64
		err := storage.GetDb().Raw(`
			WITH u AS (
				SELECT * FROM unnest(?::text[], ?::text[], ?::timestamptz[], ?::timestamptz[])
					AS u(metric_name, metric_type, first_seen, last_seen)
			), refreshed AS (
				UPDATE metric_name_index AS m SET
					metric_type = CASE WHEN u.last_seen >= m.last_seen THEN u.metric_type ELSE m.metric_type END,
					first_seen = LEAST(m.first_seen, u.first_seen),
					last_seen = GREATEST(m.last_seen, u.last_seen)
				FROM u
				WHERE m.project_id = ? AND m.metric_name = u.metric_name
					AND (u.first_seen < m.first_seen OR u.last_seen > m.last_seen + make_interval(secs => ?)
						OR (u.metric_type <> m.metric_type AND u.last_seen >= m.last_seen))
			)
			SELECT count(*) FROM u WHERE NOT EXISTS (
				SELECT 1 FROM metric_name_index AS m WHERE m.project_id = ? AND m.metric_name = u.metric_name)`,
			append(arrays, projectID, step, projectID)...,
		).Scan(&left).Error
		if err != nil {
			return fmt.Errorf("failed to update metric name index: %w", err)
		}
		reportSkipped("metric_name_index", projectID, int(left))
		return nil
	}
	result := storage.GetDb().Exec(`
		INSERT INTO metric_name_index (project_id, metric_name, metric_type, first_seen, last_seen)
		SELECT ?, * FROM unnest(?::text[], ?::text[], ?::timestamptz[], ?::timestamptz[])
		ON CONFLICT (project_id, metric_name) DO UPDATE SET
			metric_type = CASE WHEN EXCLUDED.last_seen >= metric_name_index.last_seen
				THEN EXCLUDED.metric_type ELSE metric_name_index.metric_type END,
			first_seen = LEAST(metric_name_index.first_seen, EXCLUDED.first_seen),
			last_seen = GREATEST(metric_name_index.last_seen, EXCLUDED.last_seen)
		WHERE EXCLUDED.first_seen < metric_name_index.first_seen
			OR EXCLUDED.last_seen > metric_name_index.last_seen + make_interval(secs => ?)
			OR (EXCLUDED.metric_type <> metric_name_index.metric_type
				AND EXCLUDED.last_seen >= metric_name_index.last_seen)`,
		append(append([]any{projectID}, arrays...), step)...,
	)
	if result.Error != nil {
		return fmt.Errorf("failed to update metric name index: %w", result.Error)
	}
	indexGrew("metric_name_index", projectID, result.RowsAffected)
	return nil
}

// indexFull reports whether the project has at least limit rows in table.
// A count younger than indexCountTTL answers unless the rows written since
// may have reached limit; a fresh count stops at limit.
func indexFull(table string, projectID uuid.UUID, limit int) (bool, error) {
	key := indexCountKey{table, projectID}
	now := time.Now().UTC()
	indexCounts.Lock()
	if cached, ok := indexCounts.entries[key]; ok && now.Sub(cached.at) < indexCountTTL {
		if cached.rows < int64(limit) {
			indexCounts.Unlock()
			return false, nil
		}
		if cached.exact {
			indexCounts.Unlock()
			return true, nil
		}
	}
	indexCounts.Unlock()

	var rows int64
	// table is one of this file's constants, never input.
	err := storage.GetDb().Raw(fmt.Sprintf(
		`SELECT count(*) FROM (SELECT 1 FROM %s WHERE project_id = ? LIMIT ?) AS capped`, table,
	), projectID, limit).Scan(&rows).Error
	if err != nil {
		return false, fmt.Errorf("failed to count %s rows: %w", table, err)
	}
	indexCounts.Lock()
	defer indexCounts.Unlock()
	if len(indexCounts.entries) > maxIndexCountEntries {
		for stale, cached := range indexCounts.entries {
			if now.Sub(cached.at) >= indexCountTTL {
				delete(indexCounts.entries, stale)
			}
		}
	}
	indexCounts.entries[key] = &indexCount{rows: rows, at: now, exact: true}
	return rows >= int64(limit), nil
}

// indexGrew adds written rows to table's cached count for the project.
func indexGrew(table string, projectID uuid.UUID, written int64) {
	if written <= 0 {
		return
	}
	indexCounts.Lock()
	defer indexCounts.Unlock()
	if cached, ok := indexCounts.entries[indexCountKey{table, projectID}]; ok {
		cached.rows += written
		cached.exact = false
	}
}

// LabelIndexUsage is the largest share of the label index cap any project uses, and how
// many projects are at it. An index the planner estimates well below the cap isn't counted.
func LabelIndexUsage() (share float64, full int, err error) {
	limit := float64(maxLabelIndexRowsPerProject)
	var estimate float64
	err = storage.GetDb().Raw(`SELECT GREATEST(reltuples, 0) FROM pg_class WHERE oid = 'metric_label_index'::regclass`).
		Scan(&estimate).Error
	if err != nil || estimate < limit/2 {
		return estimate / limit, 0, err
	}
	var counts []float64
	err = storage.GetDb().Raw(`SELECT count(*) FROM metric_label_index GROUP BY project_id`).Scan(&counts).Error
	for _, count := range counts {
		share = max(share, count/limit)
		if count >= limit {
			full++
		}
	}
	return share, full, err
}

func reportSkipped(table string, projectID uuid.UUID, skipped int) {
	if skipped <= 0 {
		return
	}
	telemetry.MetricLabelIndexSkipped.Add(float64(skipped))
	logger.GetLogger().Warn("metric index is at its cap; new entries left out",
		"table", table, "projectId", projectID, "skipped", skipped)
}

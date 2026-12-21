package aiusage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"obzly/internal/features/aicontent"
	logs_core "obzly/internal/features/logs/core"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
)

// Hourly rollups of the AI usage overview (Claude Code events, ai_logs)
// and the LLM overview (LLM call spans), on the Web analytics pattern: a
// leader-locked worker builds each closed hour of the projects whose AI
// views were opened lately into Postgres, and an overview whose range
// holds whole built hours reads them, and reads only the rest of its range
// (its edges, the open hour, hours not built yet) raw.
//
// A built hour is used only while the segments holding its time are the
// ones it was built from: rows that arrive late land in a new segment, a
// compaction merge replaces segments, retention removes them - any of
// these makes the hour read raw until the worker rebuilds it, so late rows
// are never lost.
const (
	rollupKindEvents = "events"
	rollupKindLLM    = "llm"
	eventsPart       = "cells"
	// maxRawRanges: a range needing more raw reads than this (many hours
	// not built or stale) is read raw whole.
	maxRawRanges = 8
	// requestedNoteEvery: how often one replica records that a project's
	// AI view was opened.
	requestedNoteEvery = 10 * time.Minute
)

var errPartialTooLarge = errors.New("too many groups to roll up")

// usageRollups reads overviews from rollups (and their raw edges).
type usageRollups struct {
	store   *rollupStore
	enabled func() bool
	// listSegments is the catalog's segments of a stream with rows in [from, to).
	listSegments func(projectID uuid.UUID, stream string, from, to time.Time) ([]*segments.SegmentRecord, error)
	// maxRows bounds a partial statement's rows (0: maxPartialRows).
	maxRows int
	noted   sync.Map
	log     *slog.Logger
}

func (r *usageRollups) partialRows() int {
	if r.maxRows > 0 {
		return r.maxRows
	}
	return maxPartialRows
}

func rollupStream(kind string) string {
	if kind == rollupKindLLM {
		return spans_core.StreamSpans
	}
	return logs_core.StreamAILogs
}

// segmentPrint is an hour's segments when its build started: uploaded
// ones, and ones still only on a writer's disk (a build may not have read
// those, so their upload makes the hour stale).
type segmentPrint struct {
	Uploaded []string `json:"u"`
	Pending  []string `json:"p"`
}

func printOf(records []*segments.SegmentRecord) []byte {
	print := segmentPrint{Uploaded: []string{}, Pending: []string{}}
	for _, record := range records {
		if record.UploadedAt != nil {
			print.Uploaded = append(print.Uploaded, record.ID.String())
		} else {
			print.Pending = append(print.Pending, record.ID.String())
		}
	}
	data, _ := json.Marshal(print)
	return data
}

// matches: current (the hour's segments now) are the ones the build saw.
func printMatches(stored []byte, current []*segments.SegmentRecord) bool {
	var print segmentPrint
	if json.Unmarshal(stored, &print) != nil || len(current) != len(print.Uploaded)+len(print.Pending) {
		return false
	}
	for _, record := range current {
		id := record.ID.String()
		if slices.Contains(print.Uploaded, id) {
			continue
		}
		if record.UploadedAt == nil && slices.Contains(print.Pending, id) {
			continue
		}
		return false
	}
	return true
}

// segmentsByHour maps each hour in [from, to) to the segments with rows in it.
func segmentsByHour(records []*segments.SegmentRecord, from, to time.Time) map[time.Time][]*segments.SegmentRecord {
	byHour := map[time.Time][]*segments.SegmentRecord{}
	for _, record := range records {
		first := record.MinTime.UTC().Truncate(time.Hour)
		if first.Before(from) {
			first = from
		}
		for hour := first; hour.Before(to) && !hour.After(record.MaxTime); hour = hour.Add(time.Hour) {
			byHour[hour] = append(byHour[hour], record)
		}
	}
	return byHour
}

// fresh: build may answer for its hour (current: the hour's segments now).
func (h *rollupHour) fresh(settings string, current []*segments.SegmentRecord) bool {
	return h.Settings == settings && printMatches(h.Segments, current)
}

// rawRange is a part of a range read raw; to is inclusive, as the views' ranges are.
type rawRange struct {
	from, to time.Time
}

type rollupPlan struct {
	hours []time.Time
	raw   []rawRange
}

// wholeHours are the hours [first, end) that lie whole in [from, to].
func wholeHours(from, to time.Time) (time.Time, time.Time) {
	first := from.UTC().Truncate(time.Hour)
	if first.Before(from) {
		first = first.Add(time.Hour)
	}
	return first, to.UTC().Truncate(time.Hour)
}

// applies: rollups are on and [from, to] holds a whole hour; bucketSeconds
// (0: no chart) must be a whole number of slots.
func (r *usageRollups) applies(from, to time.Time, bucketSeconds int64) bool {
	if !r.enabled() || bucketSeconds%int64(eventSlot/time.Second) != 0 {
		return false
	}
	first, end := wholeHours(from, to)
	return first.Before(end)
}

// noteRequested records, at most every requestedNoteEvery per replica,
// that a project's view of kind was opened, so the worker builds its hours.
func (r *usageRollups) noteRequested(projectID uuid.UUID, kind string) {
	if !r.enabled() {
		return
	}
	key := projectID.String() + "/" + kind
	now := time.Now().UTC()
	if last, ok := r.noted.Load(key); ok {
		if at, isTime := last.(time.Time); isTime && now.Sub(at) < requestedNoteEvery {
			return
		}
	}
	r.noted.Store(key, now)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.store.noteRequested(ctx, projectID, kind, now); err != nil {
		r.noted.Delete(key)
		r.log.Warn("failed to record an AI usage view for rollups", "projectId", projectID, "error", err)
	}
}

// plan splits [from, to] into fresh built hours and raw ranges; nil when
// no built hour can be used.
func (r *usageRollups) plan(
	ctx context.Context, projectID uuid.UUID, kind, settings string, from, to time.Time,
) (*rollupPlan, error) {
	first, end := wholeHours(from, to)
	if !first.Before(end) {
		return nil, nil
	}
	built, err := r.store.hours(ctx, projectID, kind, first, end)
	if err != nil || len(built) == 0 {
		return nil, err
	}
	records, err := r.listSegments(projectID, rollupStream(kind), first, end)
	if err != nil {
		return nil, err
	}
	byHour := segmentsByHour(records, first, end)
	plan := &rollupPlan{}
	cursor := from
	for hour := first; hour.Before(end); hour = hour.Add(time.Hour) {
		build := built[hour]
		if build == nil || !build.Usable || !build.fresh(settings, byHour[hour]) {
			continue
		}
		if cursor.Before(hour) {
			plan.raw = append(plan.raw, rawRange{cursor, hour.Add(-time.Nanosecond)})
		}
		plan.hours = append(plan.hours, hour)
		cursor = hour.Add(time.Hour)
	}
	if len(plan.hours) == 0 {
		return nil, nil
	}
	if !cursor.After(to) {
		plan.raw = append(plan.raw, rawRange{cursor, to})
	}
	if len(plan.raw) > maxRawRanges {
		return nil, nil
	}
	return plan, nil
}

// counted records a plan's reads.
func (p *rollupPlan) counted(kind string) {
	telemetry.AIUsageRollupHoursRead.WithLabelValues(kind).Add(float64(len(p.hours)))
	telemetry.AIUsageRollupRawRanges.WithLabelValues(kind).Add(float64(len(p.raw)))
}

// eventsState is the Claude Code events of [from, to]: built hours from
// their rollups, the rest raw. ok is false when no rollup applies.
func (r *usageRollups) eventsState(
	ctx context.Context, projectID uuid.UUID, from, to time.Time, scanBudget int64,
) (*eventsState, bool, error) {
	plan, err := r.plan(ctx, projectID, rollupKindEvents, "", from, to)
	if err != nil || plan == nil {
		return nil, false, err
	}
	parts, err := r.store.parts(ctx, projectID, rollupKindEvents, eventsPart, plan.hours)
	if err != nil {
		return nil, false, err
	}
	state := newEventsState()
	for _, hour := range plan.hours {
		data, ok := parts[hour]
		if !ok {
			return nil, false, fmt.Errorf("rollup of %s has no %s part", hour.Format(time.RFC3339), eventsPart)
		}
		hourState, err := decodeEventsState(data)
		if err != nil {
			return nil, false, err
		}
		state.merge(hourState)
	}
	for _, raw := range plan.raw {
		rawState, err := r.readEventsPartial(projectID, raw.from, raw.to, scanBudget, 0)
		if err != nil {
			return nil, false, err
		}
		state.merge(rawState)
	}
	plan.counted(rollupKindEvents)
	return state, true, nil
}

func (r *usageRollups) readEventsPartial(
	projectID uuid.UUID, from, to time.Time, scanBudget, memoryLimit int64,
) (*eventsState, error) {
	results, err := logs_core.GetAIRepository().ExecuteScopedSQL(projectID, &logs_core.ScopedSQLRequestDTO{
		From: from, To: to, MessagePrefix: eventPrefix, Statements: eventsPartialStatements(),
		ScanBudget: scanBudget, MaxRows: r.partialRows(), MemoryLimit: memoryLimit,
	})
	if err != nil {
		return nil, err
	}
	return eventsStateOf(results)
}

// llmSettings fingerprints what else shapes LLM rows: the chosen customer
// and feature attributes.
func llmSettings(projectID uuid.UUID) (string, aicontent.Settings) {
	settings := aicontent.Cached(projectID)
	fingerprint, _ := json.Marshal([]string{settings.CustomerAttribute, settings.FeatureAttribute})
	return string(fingerprint), settings
}

// llmState is the LLM calls of [from, to] with groupColumn's dimension
// ("": none). ok is false when no rollup applies.
func (r *usageRollups) llmState(
	ctx context.Context, projectID uuid.UUID, from, to time.Time, groupColumn string, scanBudget int64,
) (*llmState, bool, error) {
	fingerprint, _ := llmSettings(projectID)
	plan, err := r.plan(ctx, projectID, rollupKindLLM, fingerprint, from, to)
	if err != nil || plan == nil {
		return nil, false, err
	}
	cores, err := r.store.parts(ctx, projectID, rollupKindLLM, llmCorePart, plan.hours)
	if err != nil {
		return nil, false, err
	}
	dimName := ""
	var dims map[time.Time][]byte
	if groupColumn != "" && groupColumn != "model" {
		dimName = groupColumn
		if dims, err = r.store.parts(ctx, projectID, rollupKindLLM, "dim:"+dimName, plan.hours); err != nil {
			return nil, false, err
		}
	}
	state := newLLMState()
	for _, hour := range plan.hours {
		core, ok := cores[hour]
		if !ok {
			return nil, false, fmt.Errorf("rollup of %s has no core part", hour.Format(time.RFC3339))
		}
		hourState, err := decodeLLMState(core, dimName, dims[hour])
		if err != nil {
			return nil, false, err
		}
		state.merge(hourState)
	}
	for _, raw := range plan.raw {
		rawState, err := r.readLLMPartial(ctx, projectID, raw.from, raw.to, scanBudget)
		if err != nil {
			return nil, false, err
		}
		state.merge(rawState)
	}
	plan.counted(rollupKindLLM)
	return state, true, nil
}

func (r *usageRollups) readLLMPartial(
	ctx context.Context, projectID uuid.UUID, from, to time.Time, scanBudget int64,
) (*llmState, error) {
	_, settings := llmSettings(projectID)
	result, err := spans_core.GetSpanCoreRepository().QueryLLMCalls(ctx, projectID, &spans_core.LLMCallsQueryDTO{
		From: from, To: to, SQL: llmPartialSQL(), ScanBudget: scanBudget, MaxRows: r.partialRows(),
		CustomerAttribute: settings.CustomerAttribute, FeatureAttribute: settings.FeatureAttribute,
	})
	if err != nil {
		return nil, err
	}
	if result.Truncated {
		return nil, errPartialTooLarge
	}
	return llmStateOf(result.Rows), nil
}

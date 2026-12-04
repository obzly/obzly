package ingestion

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"obzly/internal/authz"
	logs_core "obzly/internal/features/logs/core"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/storage"

	"github.com/google/uuid"
)

const (
	// maxTrackedRefusalSources bounds one flush window's memory.
	maxTrackedRefusalSources = 5_000
	// samplesPerWindow: samples one replica keeps per source and reason per flush window.
	samplesPerWindow = 3
	// samplesKept: the newest samples stored per source, reason and hour.
	samplesKept = 5
	// A sample's fields and texts are capped: they are only there to recognise the record.
	maxSampleFields = 20
	maxSampleText   = 200
	// refusedSourcesShown: the sources listed per reason on the status.
	refusedSourcesShown = 5
	// refusalDetailSources and refusalDetailRows bound the detail of one reason.
	refusalDetailSources = 20
	refusalDetailRows    = 2_000
)

// RefusedLog is a log record a receiver refused, as sent: Fields are normalized
// (attrnames.NormalizeMap).
type RefusedLog struct {
	Timestamp string
	Level     string
	Message   string
	Fields    map[string]any
}

type refusalSourceKey struct {
	projectID uuid.UUID
	hour      int64
	signal    string
	reason    string
	sourceKey string
}

type refusalSourceEntry struct {
	identifiedBy string
	attributes   map[string]string
	count        int64
	last         time.Time
	samples      []RefusedSampleDTO
}

type refusalSourceRow struct {
	Signal       string
	Reason       string
	SourceKey    string
	IdentifiedBy string
	Attributes   []byte
	Count        int64
	LastAt       time.Time
	Samples      []byte
}

// RefusedLogs records who sent each refused log record (the same source identity as the status),
// keeping a few samples per source, so the status can say where refusals come from and what
// they looked like. Refused still counts them.
func (t *Tracker) RefusedLogs(projectID uuid.UUID, reason string, logs []RefusedLog) {
	if len(logs) == 0 {
		return
	}
	if !reasonPattern.MatchString(reason) {
		reason = RefusedOther
	}
	now := t.now()
	hour := now.Truncate(time.Hour).Unix()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refusalSources == nil {
		t.refusalSources = map[refusalSourceKey]*refusalSourceEntry{}
	}
	for _, log := range logs {
		get := fieldGetter(log.Fields)
		identity := identify(get)
		key := refusalSourceKey{projectID, hour, SignalLogs, reason, sourceKey(identity.key)}
		entry, ok := t.refusalSources[key]
		if !ok {
			if len(t.refusalSources) >= maxTrackedRefusalSources {
				continue
			}
			entry = &refusalSourceEntry{
				identifiedBy: identity.by, attributes: identityAttributes(get, identity.by),
			}
			t.refusalSources[key] = entry
		}
		entry.count++
		entry.last = now
		if len(entry.samples) < samplesPerWindow {
			entry.samples = append(entry.samples, sampleOf(log, now))
		}
	}
}

// RefusalDetail is who sent a project's records refused for signal and reason in the last
// refusedWindow, most first, with samples. Any project role may read it.
func (s *Service) RefusalDetail(
	ctx context.Context,
	user *users_models.User,
	projectID uuid.UUID,
	signal, reason string,
) (*RefusalDetailDTO, error) {
	decision, err := authz.Authorize(ctx, user, authz.ProjectRead, authz.Project(projectID))
	if err != nil {
		return nil, fmt.Errorf("failed to verify project access: %w", err)
	}
	if !decision.Allowed {
		return nil, ErrForbidden
	}
	now := s.now()
	since := now.Add(-refusedWindow)
	rows, err := s.repo.refusalSourceRows(ctx, projectID, since, signal, reason)
	if err != nil {
		return nil, err
	}
	totals, err := s.repo.sumRefusals(ctx, projectID, since)
	if err != nil {
		return nil, err
	}
	detail := &RefusalDetailDTO{
		Signal: signal, Reason: reason, WindowHours: int(refusedWindow / time.Hour),
		Retried: retriedReasons[reason], Sources: []RefusedSourceDetailDTO{},
	}
	for _, total := range totals {
		if total.Signal == signal && total.Reason == reason {
			detail.Count, detail.LastAt = total.Count, total.LastAt.UTC()
		}
	}
	for _, source := range groupRefusalSources(rows, refusalDetailSources) {
		detail.Sources = append(detail.Sources, source)
		detail.Attributed += source.Count
	}
	return detail, nil
}

// writeRefusalSources adds a flush window's per-source refusals; a source's samples are its
// newest samplesKept for the hour.
func (r *repository) writeRefusalSources(ctx context.Context, entries map[refusalSourceKey]*refusalSourceEntry) error {
	if len(entries) == 0 {
		return nil
	}
	keys := make([]refusalSourceKey, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.projectID != b.projectID {
			return a.projectID.String() < b.projectID.String()
		}
		if a.hour != b.hour {
			return a.hour < b.hour
		}
		return a.signal+a.reason+a.sourceKey < b.signal+b.reason+b.sourceKey
	})
	var projects, signals, reasons, sources, identifiedBy, attributes, counts, samples []string
	var hours, lasts []time.Time
	for _, key := range keys {
		entry := entries[key]
		attributesJSON, _ := json.Marshal(entry.attributes)
		samplesJSON, _ := json.Marshal(entry.samples)
		projects = append(projects, key.projectID.String())
		hours = append(hours, time.Unix(key.hour, 0).UTC())
		signals = append(signals, key.signal)
		reasons = append(reasons, key.reason)
		sources = append(sources, key.sourceKey)
		identifiedBy = append(identifiedBy, entry.identifiedBy)
		attributes = append(attributes, string(attributesJSON))
		counts = append(counts, strconv.FormatInt(entry.count, 10))
		lasts = append(lasts, entry.last)
		samples = append(samples, string(samplesJSON))
	}
	err := storage.GetDb().WithContext(ctx).Exec(`
		INSERT INTO ingestion_refusal_sources
			(project_id, hour, signal, reason, source_key, identified_by, attributes, count, last_at, samples)
		SELECT s.p, s.h, s.sig, s.r, s.k, s.b, s.a::jsonb, s.n, s.l, s.smp::jsonb
		FROM unnest(?::uuid[], ?::timestamptz[], ?::text[], ?::text[], ?::text[], ?::text[], ?::text[],
			?::bigint[], ?::timestamptz[], ?::text[]) AS s(p, h, sig, r, k, b, a, n, l, smp)
		WHERE EXISTS (SELECT 1 FROM projects WHERE id = s.p)
		ORDER BY s.p, s.h, s.sig, s.r, s.k
		ON CONFLICT (project_id, hour, signal, reason, source_key) DO UPDATE SET
			identified_by = EXCLUDED.identified_by,
			attributes = EXCLUDED.attributes,
			count = ingestion_refusal_sources.count + EXCLUDED.count,
			last_at = GREATEST(ingestion_refusal_sources.last_at, EXCLUDED.last_at),
			samples = (
				SELECT coalesce(jsonb_agg(kept.e ORDER BY (kept.e->>'receivedAt')::timestamptz DESC), '[]'::jsonb)
				FROM (
					SELECT el.e FROM jsonb_array_elements(EXCLUDED.samples || ingestion_refusal_sources.samples) AS el(e)
					ORDER BY (el.e->>'receivedAt')::timestamptz DESC
					LIMIT `+strconv.Itoa(samplesKept)+`
				) AS kept
			)`,
		storage.TextArray(projects), storage.TimeArray(hours), storage.TextArray(signals),
		storage.TextArray(reasons), storage.TextArray(sources), storage.TextArray(identifiedBy),
		storage.TextArray(attributes), storage.TextArray(counts), storage.TimeArray(lasts),
		storage.TextArray(samples),
	).Error
	if err != nil {
		return fmt.Errorf("failed to write ingestion refusal sources: %w", err)
	}
	return nil
}

// refusalSourceRows reads a project's per-source refusals since since, newest first; signal and
// reason narrow them when set.
func (r *repository) refusalSourceRows(
	ctx context.Context,
	projectID uuid.UUID,
	since time.Time,
	signal, reason string,
) ([]refusalSourceRow, error) {
	query := `SELECT signal, reason, source_key, identified_by, attributes, count, last_at, samples
		FROM ingestion_refusal_sources WHERE project_id = ? AND hour >= ?`
	args := []any{projectID, since.Truncate(time.Hour)}
	if signal != "" {
		query += " AND signal = ? AND reason = ?"
		args = append(args, signal, reason)
	}
	var rows []refusalSourceRow
	err := storage.GetDb().WithContext(ctx).Raw(query+" ORDER BY last_at DESC LIMIT ?",
		append(args, refusalDetailRows)...).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to read ingestion refusal sources: %w", err)
	}
	return rows, nil
}

// withRefusedSources fills each refusal's top sources from rows.
func withRefusedSources(refused []RefusedDTO, rows []refusalSourceRow) {
	byReason := map[[2]string][]refusalSourceRow{}
	for _, row := range rows {
		key := [2]string{row.Signal, row.Reason}
		byReason[key] = append(byReason[key], row)
	}
	for i := range refused {
		grouped := groupRefusalSources(byReason[[2]string{refused[i].Signal, refused[i].Reason}], refusedSourcesShown)
		refused[i].Sources = make([]RefusedSourceDTO, 0, len(grouped))
		for _, source := range grouped {
			refused[i].Sources = append(refused[i].Sources, source.RefusedSourceDTO)
		}
	}
}

// groupRefusalSources sums hourly rows per source, most refused first, keeping each source's
// newest samples and attributes.
func groupRefusalSources(rows []refusalSourceRow, limit int) []RefusedSourceDetailDTO {
	bySource := map[string]*RefusedSourceDetailDTO{}
	var order []string
	for _, row := range rows {
		source, ok := bySource[row.SourceKey]
		if !ok {
			source = &RefusedSourceDetailDTO{
				RefusedSourceDTO: RefusedSourceDTO{ID: row.SourceKey, IdentifiedBy: row.IdentifiedBy},
				Samples:          []RefusedSampleDTO{},
			}
			// Rows come newest first: the first row's attributes are the newest.
			var attributes map[string]string
			_ = json.Unmarshal(row.Attributes, &attributes)
			status := SourceStatusDTO{IdentifiedBy: row.IdentifiedBy}
			describe(&status, attributes)
			source.Name, source.Location = status.Name, status.Location
			bySource[row.SourceKey] = source
			order = append(order, row.SourceKey)
		}
		source.Count += row.Count
		if row.LastAt.After(source.LastAt) {
			source.LastAt = row.LastAt.UTC()
		}
		var samples []RefusedSampleDTO
		_ = json.Unmarshal(row.Samples, &samples)
		source.Samples = append(source.Samples, samples...)
	}
	grouped := make([]RefusedSourceDetailDTO, 0, len(order))
	for _, key := range order {
		source := bySource[key]
		sort.Slice(source.Samples, func(i, j int) bool {
			return source.Samples[i].ReceivedAt.After(source.Samples[j].ReceivedAt)
		})
		if len(source.Samples) > samplesKept {
			source.Samples = source.Samples[:samplesKept]
		}
		grouped = append(grouped, *source)
	}
	sort.SliceStable(grouped, func(i, j int) bool { return grouped[i].Count > grouped[j].Count })
	if len(grouped) > limit {
		grouped = grouped[:limit]
	}
	return grouped
}

func fieldGetter(fields map[string]any) attributeGetter {
	return func(name string) string {
		value, ok := fields[name]
		if !ok || value == nil {
			return ""
		}
		if text, isText := value.(string); isText {
			return text
		}
		return logs_core.StringifyFieldValue(value)
	}
}

// sampleOf keeps enough of a refused record to recognise it: its time and level, the start of
// its message (or what a blank one was made of) and up to maxSampleFields of its fields.
func sampleOf(log RefusedLog, receivedAt time.Time) RefusedSampleDTO {
	sample := RefusedSampleDTO{
		ReceivedAt: receivedAt, Timestamp: capText(log.Timestamp), Level: capText(log.Level),
		MessageBytes: len(log.Message),
	}
	if strings.TrimSpace(log.Message) == "" {
		sample.Blank = describeBlank(log.Message)
	} else {
		sample.Message = capText(log.Message)
	}
	names := make([]string, 0, len(log.Fields))
	for name := range log.Fields {
		names = append(names, name)
	}
	sort.Strings(names)
	get := fieldGetter(log.Fields)
	for _, name := range names {
		if len(sample.Fields) == maxSampleFields {
			break
		}
		if value := get(name); value != "" {
			if sample.Fields == nil {
				sample.Fields = map[string]string{}
			}
			sample.Fields[name] = capText(value)
		}
	}
	return sample
}

// describeBlank says what a blank message was made of: "empty", or e.g. "3 spaces, 1 tab".
func describeBlank(message string) string {
	if message == "" {
		return "empty"
	}
	counts := map[string]int{}
	var order []string
	for _, r := range message {
		name := "other whitespace"
		switch r {
		case ' ':
			name = "space"
		case '\t':
			name = "tab"
		case '\n':
			name = "newline"
		case '\r':
			name = "carriage return"
		}
		if !unicode.IsSpace(r) {
			name = "other"
		}
		if counts[name] == 0 {
			order = append(order, name)
		}
		counts[name]++
	}
	parts := make([]string, 0, len(order))
	for _, name := range order {
		count := counts[name]
		if count > 1 && name != "other whitespace" {
			name += "s"
		}
		parts = append(parts, fmt.Sprintf("%d %s", count, name))
	}
	return strings.Join(parts, ", ")
}

func capText(text string) string {
	text = strings.ReplaceAll(text, "\x00", "")
	if len(text) <= maxSampleText {
		return text
	}
	cut := maxSampleText
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

package ingestion

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	projects_models "obzly/internal/features/projects/models"
	"obzly/internal/storage"

	"github.com/google/uuid"
)

const (
	// sampledRetention: how long counts of what log sampling rules did are kept.
	sampledRetention = 7 * 24 * time.Hour
	// maxTrackedSampled bounds one flush window's memory: 50 rules a project.
	maxTrackedSampled = 10_000
)

// SampledCount is what one log sampling rule did to a batch.
type SampledCount struct {
	Matched, Removed int64
	// OlderPattern: the rule matched by an earlier pattern version's hash.
	OlderPattern bool
}

type sampledKey struct {
	projectID uuid.UUID
	hour      int64
	rule      string
}

type sampledEntry struct {
	SampledCount

	last time.Time
}

// LogsSampled adds what each of rules did to an accepted batch (counts by the
// rule's index; nil when none matched).
func (t *Tracker) LogsSampled(projectID uuid.UUID, rules projects_models.LogSampleRules, counts []SampledCount) {
	if len(counts) == 0 {
		return
	}
	now := t.now()
	hour := now.Truncate(time.Hour).Unix()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sampled == nil {
		t.sampled = map[sampledKey]*sampledEntry{}
	}
	for i, count := range counts {
		if count.Matched == 0 {
			continue
		}
		key := sampledKey{projectID, hour, rules[i].Key()}
		entry, ok := t.sampled[key]
		if !ok {
			if len(t.sampled) >= maxTrackedSampled {
				continue
			}
			entry = &sampledEntry{}
			t.sampled[key] = entry
		}
		entry.Matched += count.Matched
		entry.Removed += count.Removed
		entry.OlderPattern = entry.OlderPattern || count.OlderPattern
		entry.last = now
	}
}

// writeSampled adds a flush window's sampling counts; a project deleted
// meanwhile writes nothing. Rows go in key order, so replicas lock them alike.
func (r *repository) writeSampled(ctx context.Context, sampled map[sampledKey]*sampledEntry) error {
	if len(sampled) == 0 {
		return nil
	}
	keys := make([]sampledKey, 0, len(sampled))
	for key := range sampled {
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
		return a.rule < b.rule
	})
	var projects, rules, matched, removed, older []string
	var hours, lasts []time.Time
	for _, key := range keys {
		entry := sampled[key]
		projects = append(projects, key.projectID.String())
		hours = append(hours, time.Unix(key.hour, 0).UTC())
		rules = append(rules, key.rule)
		matched = append(matched, strconv.FormatInt(entry.Matched, 10))
		removed = append(removed, strconv.FormatInt(entry.Removed, 10))
		older = append(older, strconv.FormatBool(entry.OlderPattern))
		lasts = append(lasts, entry.last)
	}
	err := storage.GetDb().WithContext(ctx).Exec(`
		INSERT INTO log_sampling_counts (project_id, hour, rule_key, matched, removed, older_pattern, last_at)
		SELECT s.p, s.h, s.r, s.m, s.d, s.o, s.l
		FROM unnest(?::uuid[], ?::timestamptz[], ?::text[], ?::bigint[], ?::bigint[], ?::boolean[], ?::timestamptz[])
			AS s(p, h, r, m, d, o, l)
		WHERE EXISTS (SELECT 1 FROM projects WHERE id = s.p)
		ORDER BY s.p, s.h, s.r
		ON CONFLICT (project_id, hour, rule_key) DO UPDATE SET
			matched = log_sampling_counts.matched + EXCLUDED.matched,
			removed = log_sampling_counts.removed + EXCLUDED.removed,
			older_pattern = log_sampling_counts.older_pattern OR EXCLUDED.older_pattern,
			last_at = GREATEST(log_sampling_counts.last_at, EXCLUDED.last_at)`,
		storage.TextArray(projects), storage.TimeArray(hours), storage.TextArray(rules), storage.TextArray(matched),
		storage.TextArray(removed), storage.TextArray(older), storage.TimeArray(lasts),
	).Error
	if err != nil {
		return fmt.Errorf("failed to write log sampling counts: %w", err)
	}
	return nil
}

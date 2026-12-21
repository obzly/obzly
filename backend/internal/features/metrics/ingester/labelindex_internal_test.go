package metrics_ingester

import (
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_UpdateLabelIndex_WhenProjectAtCap_RefreshesKnownRowsOnly(t *testing.T) {
	previousLabels, previousNames := maxLabelIndexRowsPerProject, maxNameIndexRowsPerProject
	maxLabelIndexRowsPerProject, maxNameIndexRowsPerProject = 2, 1
	t.Cleanup(func() { maxLabelIndexRowsPerProject, maxNameIndexRowsPerProject = previousLabels, previousNames })
	projectID := uuid.New()
	t.Cleanup(func() {
		storage.GetDb().Exec(`DELETE FROM metric_label_index WHERE project_id = ?`, projectID)
		storage.GetDb().Exec(`DELETE FROM metric_name_index WHERE project_id = ?`, projectID)
	})
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	entry := func(name, labels string, seen time.Time) *seriesEntry {
		return &seriesEntry{metricName: name, labels: labels, metricType: "gauge", firstSeen: seen, lastSeen: seen}
	}

	require.NoError(t, updateLabelIndex(projectID, map[uint64]*seriesEntry{
		1: entry("http_requests", `{"pod":"web-1"}`, start),
		2: entry("http_requests", `{"pod":"web-2"}`, start),
	}))
	later := start.Add(30 * time.Minute)
	require.NoError(t, updateLabelIndex(projectID, map[uint64]*seriesEntry{
		3: entry("http_requests", `{"pod":"web-1"}`, later),
		4: entry("http_requests", `{"pod":"web-3"}`, later),
		5: entry("invented_metric", `{"pod":"web-4"}`, later),
	}))

	var values []string
	require.NoError(t, storage.GetDb().Raw(`SELECT label_value FROM metric_label_index WHERE project_id = ?
		ORDER BY label_value`, projectID).Scan(&values).Error)
	require.Equal(t, []string{"web-1", "web-2"}, values)
	var lastSeen time.Time
	require.NoError(t, storage.GetDb().Raw(`SELECT last_seen FROM metric_label_index WHERE project_id = ?
		AND label_value = 'web-1'`, projectID).Scan(&lastSeen).Error)
	require.WithinDuration(t, later, lastSeen, time.Second)
	var names []string
	require.NoError(t, storage.GetDb().Raw(`SELECT metric_name FROM metric_name_index WHERE project_id = ?`,
		projectID).Scan(&names).Error)
	require.Equal(t, []string{"http_requests"}, names)
}

// Entries left out at the cap mark their samples' span as the project's
// label index gap, widened by later skips; a flush that skips nothing
// leaves it alone.
func Test_UpdateLabelIndex_WhenEntriesLeftOut_RecordsTheGap(t *testing.T) {
	previous := maxLabelIndexRowsPerProject
	maxLabelIndexRowsPerProject = 1
	t.Cleanup(func() { maxLabelIndexRowsPerProject = previous })
	projectID := uuid.New()
	require.NoError(t, storage.GetDb().Exec(
		`INSERT INTO metric_series_coverage (project_id, since) VALUES (?, now())`, projectID).Error)
	t.Cleanup(func() {
		storage.GetDb().Exec(`DELETE FROM metric_label_index WHERE project_id = ?`, projectID)
		storage.GetDb().Exec(`DELETE FROM metric_name_index WHERE project_id = ?`, projectID)
		storage.GetDb().Exec(`DELETE FROM metric_series_coverage WHERE project_id = ?`, projectID)
	})
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	entry := func(pod string, first, last time.Time) *seriesEntry {
		return &seriesEntry{metricName: "cpu", labels: `{"pod":"` + pod + `"}`, metricType: "gauge",
			firstSeen: first, lastSeen: last}
	}
	gap := func() (*time.Time, *time.Time) {
		var row struct{ LabelIndexGapFrom, LabelIndexGapTo *time.Time }
		require.NoError(t, storage.GetDb().Raw(`SELECT label_index_gap_from, label_index_gap_to
			FROM metric_series_coverage WHERE project_id = ?`, projectID).Scan(&row).Error)
		return row.LabelIndexGapFrom, row.LabelIndexGapTo
	}

	require.NoError(t, updateLabelIndex(projectID, map[uint64]*seriesEntry{1: entry("job-1", start, start)}))
	from, to := gap()
	require.Nil(t, from, "nothing left out yet")
	require.Nil(t, to)

	require.NoError(t, updateLabelIndex(projectID, map[uint64]*seriesEntry{
		2: entry("job-2", start.Add(10*time.Minute), start.Add(12*time.Minute)),
	}))
	from, to = gap()
	require.WithinDuration(t, start.Add(10*time.Minute), *from, time.Second)
	require.WithinDuration(t, start.Add(12*time.Minute), *to, time.Second)

	require.NoError(t, updateLabelIndex(projectID, map[uint64]*seriesEntry{
		3: entry("job-3", start.Add(20*time.Minute), start.Add(25*time.Minute)),
	}))
	from, to = gap()
	require.WithinDuration(t, start.Add(10*time.Minute), *from, time.Second)
	require.WithinDuration(t, start.Add(25*time.Minute), *to, time.Second)

	require.NoError(t, updateLabelIndex(projectID, map[uint64]*seriesEntry{
		4: entry("job-1", start.Add(40*time.Minute), start.Add(40*time.Minute)),
	}))
	_, to = gap()
	require.WithinDuration(t, start.Add(25*time.Minute), *to, time.Second, "a known value refreshed")
}

// Every flush used to move last_seen on every active value, rewriting the
// row and its index entries; now only a sighting LabelIndexLastSeenStep newer
// (or an earlier first sighting) changes the row.
func Test_UpdateLabelIndex_SeenAgainWithinTheStep_LeavesTheRowAlone(t *testing.T) {
	projectID := uuid.New()
	t.Cleanup(func() {
		storage.GetDb().Exec(`DELETE FROM metric_label_index WHERE project_id = ?`, projectID)
		storage.GetDb().Exec(`DELETE FROM metric_name_index WHERE project_id = ?`, projectID)
	})
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	flush := func(seen time.Time) {
		require.NoError(t, updateLabelIndex(projectID, map[uint64]*seriesEntry{1: {
			metricName: "http_requests", labels: `{"pod":"web-1"}`, metricType: "counter",
			firstSeen: seen, lastSeen: seen,
		}}))
	}
	type row struct {
		LastSeen time.Time
		Xmin     string
	}
	read := func(table string) row {
		var r row
		require.NoError(t, storage.GetDb().Raw(`SELECT last_seen, xmin::text AS xmin FROM `+table+
			` WHERE project_id = ?`, projectID).Scan(&r).Error)
		return r
	}

	flush(start)
	label, name := read("metric_label_index"), read("metric_name_index")

	flush(start.Add(time.Minute))
	require.Equal(t, label, read("metric_label_index"), "not rewritten")
	require.Equal(t, name, read("metric_name_index"), "not rewritten")

	later := start.Add(metrics_core.LabelIndexLastSeenStep + time.Minute)
	flush(later)
	require.WithinDuration(t, later, read("metric_label_index").LastSeen, time.Second)
	require.WithinDuration(t, later, read("metric_name_index").LastSeen, time.Second)
}

// The cap check counted up to 2M rows on every flush; a recent count now
// answers until the rows written since may reach the cap.
func Test_IndexFull_RecentCount_AnswersUntilWritesMayReachTheCap(t *testing.T) {
	projectID := uuid.New()
	t.Cleanup(func() { storage.GetDb().Exec(`DELETE FROM metric_name_index WHERE project_id = ?`, projectID) })
	insert := func(name string) {
		require.NoError(t, storage.GetDb().Exec(`INSERT INTO metric_name_index
			(project_id, metric_name, metric_type, first_seen, last_seen) VALUES (?, ?, 'gauge', now(), now())`,
			projectID, name).Error)
	}

	full, err := indexFull("metric_name_index", projectID, 2)
	require.NoError(t, err)
	require.False(t, full)

	insert("a")
	insert("b")
	full, err = indexFull("metric_name_index", projectID, 2)
	require.NoError(t, err)
	require.False(t, full, "answered from the count, which saw no rows")

	indexGrew("metric_name_index", projectID, 2)
	full, err = indexFull("metric_name_index", projectID, 2)
	require.NoError(t, err)
	require.True(t, full, "writes may have reached the cap, so it counts again")
}

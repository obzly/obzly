package posture

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

// A finding resolved past the retention goes with its history; an open one
// stays, whatever its age. Scores older than theirs go too.
func Test_DeleteExpired_RemovesLongResolvedFindingsWithTheirEventsAndOldScores(t *testing.T) {
	f := newFixture(t, "Posture retention")
	f.send(t, f.batch(testNow.AddDate(0, 0, -200),
		[]spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8", "EC2.8"})},
		finding("S3.8", bucketA, spec.SeverityHigh), finding("EC2.8", instance, spec.SeverityHigh)))
	f.send(t, f.batch(testNow.AddDate(0, 0, -150),
		[]spec.PostureRun{nativeRun("eu-west-1", []string{"EC2.8"}, []string{"S3.8"})},
		finding("S3.8", bucketA, spec.SeverityHigh)))
	resolved := f.find(t, "EC2.8")
	require.Equal(t, StatusResolved, resolved.Status)
	scoreDays := func() []string {
		var days []string
		require.NoError(t, storage.GetDb().Raw(`SELECT to_char(day, 'YYYY-MM-DD') FROM posture_scores_daily
			WHERE project_id = ? ORDER BY day`, f.project).Scan(&days).Error)
		return days
	}
	require.Len(t, scoreDays(), 2)

	require.NoError(t, deleteExpired(context.Background(), f.project, testNow, 0, 0))
	assert.Equal(t, StatusResolved, f.find(t, "EC2.8").Status, "0 keeps forever")

	require.NoError(t, deleteExpired(context.Background(), f.project, testNow, 90, 160))

	var listed FindingsResponse
	test_utils.MakePostRequestAndUnmarshal(t, f.router, "/api/v1/posture/findings", f.auth,
		FindingsRequest{Filters: Filters{Status: "all"}}, 200, &listed)
	require.Len(t, listed.Findings, 1)
	assert.Equal(t, "S3.8", listed.Findings[0].Control, "open, however old")
	var events int64
	require.NoError(t, storage.GetDb().Model(&Event{}).Where("finding_id = ?", resolved.ID).Count(&events).Error)
	assert.Zero(t, events)
	assert.Equal(t, []string{testNow.AddDate(0, 0, -150).Format(dayLayout)}, scoreDays())
}

// Lists leave each finding's evidence out ({}); the finding's own page has it.
func Test_FindingsList_LeavesEvidenceOut_TheDetailHasIt(t *testing.T) {
	f := newFixture(t, "Posture evidence")
	withEvidence := finding("S3.8", bucketA, spec.SeverityHigh)
	withEvidence.Evidence = map[string]string{"name": "contoso-assets", "publicAccess": "on"}
	f.send(t, f.batch(testNow, []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8"})}, withEvidence))

	listed := f.find(t, "S3.8")
	assert.Equal(t, stringMap{}, listed.Evidence)
	assert.Equal(t, stringMap{"name": "contoso-assets", "publicAccess": "on"}, f.detail(t, listed.ID).Evidence)
}

// A batch of many findings is written in a few statements, not one per
// finding; first seen, status and history still come out right.
func Test_Merge_ABatchOfManyFindings_WritesThemInAFewStatements(t *testing.T) {
	f := newFixture(t, "Posture merge statements")
	const findings = 400
	failed := make([]string, 0, findings)
	items := make([]spec.PostureFinding, 0, findings)
	for i := range findings {
		control := fmt.Sprintf("S3.%d", i)
		failed = append(failed, control)
		items = append(items, finding(control, bucketA, spec.SeverityMedium))
	}
	runs := []spec.PostureRun{nativeRun("eu-west-1", nil, failed)}
	merge := func(at time.Time, items []spec.PostureFinding) int64 {
		counter := &statementCounter{}
		db := storage.GetDb().Session(&gorm.Session{Logger: counter})
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			return f.service.merge(tx, f.project, f.connection, f.batch(at, runs, items...))
		}))
		return counter.statements.Load()
	}

	opened := merge(testNow.Add(-2*time.Hour), items)
	seenAgain := merge(testNow.Add(-time.Hour), items)
	resolvedHalf := merge(testNow, items[:findings/2])
	t.Logf("statements for %d findings: opened %d, seen again %d, half resolved %d",
		findings, opened, seenAgain, resolvedHalf)

	for _, count := range []int64{opened, seenAgain, resolvedHalf} {
		assert.Less(t, count, int64(30))
	}
	first := f.find(t, "S3.0")
	assert.Equal(t, StatusOpen, first.Status)
	assert.WithinDuration(t, testNow.Add(-2*time.Hour), first.FirstSeen, time.Second)
	assert.WithinDuration(t, testNow, first.LastSeen, time.Second)
	last := f.find(t, fmt.Sprintf("S3.%d", findings-1))
	assert.Equal(t, StatusResolved, last.Status)
	assert.Equal(t, []string{EventResolved, EventOpened}, kinds(f.detail(t, last.ID).Events))
	var count int64
	require.NoError(t, storage.GetDb().Model(&Finding{}).Where("project_id = ?", f.project).Count(&count).Error)
	assert.Equal(t, int64(findings), count)
}

// statementCounter counts the statements a session runs.
type statementCounter struct {
	statements atomic.Int64
}

func (c *statementCounter) LogMode(gormlogger.LogLevel) gormlogger.Interface { return c }
func (c *statementCounter) Info(context.Context, string, ...any)             {}
func (c *statementCounter) Warn(context.Context, string, ...any)             {}
func (c *statementCounter) Error(context.Context, string, ...any)            {}
func (c *statementCounter) Trace(context.Context, time.Time, func() (string, int64), error) {
	c.statements.Add(1)
}

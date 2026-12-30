package posture

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"obzly/internal/storage"
)

// Trends must equal a recount of every period from the findings' own histories.
func Test_Trends_MatchARecountOfEveryPeriod(t *testing.T) {
	f := newFixture(t, "Posture trends recount")
	seedFindings(t, f, 300)
	var findings []Finding
	require.NoError(t, storage.GetDb().Where("project_id = ?", f.project).Find(&findings).Error)
	var events []Event
	require.NoError(t, storage.GetDb().Where("project_id = ?", f.project).Order("at, id").Find(&events).Error)
	severities := map[uuid.UUID]string{}
	for _, finding := range findings {
		severities[finding.ID] = finding.Severity
	}

	for _, request := range []TrendsRequest{
		{From: "2026-10-12", To: "2026-11-10", Granularity: "daily"},
		{From: "2026-08-15", To: "2026-11-10", Granularity: "monthly"},
		{From: "2026-09-01", To: "2026-11-10", Granularity: "quarterly", Filters: Filters{Severity: []string{"high"}}},
	} {
		trends, err := f.service.Trends(context.Background(), []uuid.UUID{f.project}, request)
		require.NoError(t, err)
		require.NotEmpty(t, trends.Periods)
		for _, period := range trends.Periods {
			from, err := time.Parse(dayLayout, period.From)
			require.NoError(t, err)
			end, err := time.Parse(dayLayout, period.To)
			require.NoError(t, err)
			end = end.AddDate(0, 0, 1)
			last := map[uuid.UUID]string{}
			opened, resolved := 0, 0
			for _, event := range events {
				if len(request.Filters.Severity) > 0 && severities[event.FindingID] != "high" ||
					!event.At.Before(end) || event.Kind == EventSuppressed {
					continue
				}
				last[event.FindingID] = event.Kind
				if event.At.Before(from) {
					continue
				}
				if event.Kind == EventResolved {
					resolved++
				} else {
					opened++
				}
			}
			open := map[string]int{}
			for id, kind := range last {
				if kind != EventResolved {
					open[severities[id]]++
				}
			}
			name := request.Granularity + " " + period.Key
			assert.Equal(t, open, period.Open, name)
			assert.Equal(t, opened, period.Opened, name)
			assert.Equal(t, resolved, period.Resolved, name)
		}
	}
}

// The database was asked three times per period: 270 queries for 90 days.
func Test_Trends_AskTheDatabaseAFewTimes_HoweverManyPeriods(t *testing.T) {
	f := newFixture(t, "Posture trends statements")
	seedFindings(t, f, 20)
	counter := &statementCounter{}
	db := storage.GetDb().Session(&gorm.Session{Logger: counter})

	list, err := periods(testNow.Truncate(24*time.Hour).AddDate(0, 0, -89), testNow.Truncate(24*time.Hour), "daily")
	require.NoError(t, err)
	require.Len(t, list, 90)
	_, err = f.service.trends(db, []uuid.UUID{f.project}, list, Filters{})

	require.NoError(t, err)
	assert.LessOrEqual(t, counter.statements.Load(), int64(5))
}

func Benchmark_Trends_50000Findings(b *testing.B) {
	f := newFixture(b, "Posture trends benchmark")
	seedFindings(b, f, 50_000)
	for name, from := range map[string]string{"90 days": "2026-08-13", "8 days": "2026-11-03"} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				_, err := f.service.Trends(context.Background(), []uuid.UUID{f.project},
					TrendsRequest{From: from, To: "2026-11-10", Granularity: "daily"})
				require.NoError(b, err)
			}
		})
	}
}

// seedFindings writes findings opened over the last 120 days: two in three resolved later, one in
// six opened again, one in ten suppressed.
func seedFindings(t testing.TB, f *fixture, count int) {
	t.Helper()
	db := storage.GetDb()
	require.NoError(t, db.Exec(fmt.Sprintf(`INSERT INTO posture_findings (project_id, connection_id, connection_name,
			provider, account, region, source, control, title, severity, resource_key, standards, status, first_seen,
			last_seen)
		SELECT ?, ?, 'Contoso-Prod', 'aws', '111122223333', 'eu-west-1', 'native', 'S3.' || (n %% 40), 'fails',
			(ARRAY['critical','high','medium','low'])[1 + n %% 4], 'arn:aws:s3:::contoso-' || n,
			jsonb_build_array(jsonb_build_object('standard', 'aws-fsbp', 'control', 'S3.' || (n %% 40))),
			CASE WHEN n %% 3 > 0 AND n %% 6 <> 1 THEN 'resolved' ELSE 'open' END,
			?::timestamptz - (n * 7919 %% 120) * interval '1 day', now()
		FROM generate_series(1, %d) n`, count), f.project, f.connection, testNow).Error)
	for _, step := range []struct{ kind, where, after string }{
		{EventOpened, "true", "0 hours"},
		{EventResolved, "split_part(resource_key, '-', 2)::int % 3 > 0", "9 days"},
		{EventReopened, "split_part(resource_key, '-', 2)::int % 6 = 1", "13 days"},
		{EventSuppressed, "split_part(resource_key, '-', 2)::int % 10 = 0", "15 days"},
	} {
		require.NoError(t, db.Exec(`INSERT INTO posture_finding_events (finding_id, project_id, kind, severity, at)
			SELECT id, project_id, ?, severity, first_seen + ?::interval FROM posture_findings
			WHERE project_id = ? AND `+step.where, step.kind, step.after, f.project).Error)
	}
	require.NoError(
		t,
		db.Exec(`INSERT INTO posture_scores_daily (project_id, connection_id, standard, day, passed, failed)
		SELECT ?, ?, 'aws-fsbp', '2026-11-10'::date - n, 100 + n % 7, 40 - n % 7 FROM generate_series(0, 119) n`,
			f.project, f.connection).Error,
	)
	require.NoError(t, db.Exec(`ANALYZE posture_findings, posture_finding_events, posture_scores_daily`).Error)
}

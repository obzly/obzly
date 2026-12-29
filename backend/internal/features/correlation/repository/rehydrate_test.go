package correlation_repository_test

import (
	"context"
	"os"
	"testing"
	"time"

	correlation_core "obzly/internal/features/correlation/core"
	correlation_repository "obzly/internal/features/correlation/repository"
	logs_core "obzly/internal/features/logs/core"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Session detail looks its signals up around their own times: segments
// weeks older are never opened (with their files gone it still answers),
// and a missing signal only widens to a day around its time.
func Test_GetSessionDetail_LooksSignalsUpAroundTheirTimes(t *testing.T) {
	projectID := createTestProject(t)
	repo := correlation_repository.New()
	now := time.Now().UTC().Truncate(time.Millisecond)
	longAgo := now.Add(-40 * 24 * time.Hour)

	store := func(at time.Time, logID uuid.UUID, traceID, spanID string) {
		require.NoError(t, logs_core.GetLogCoreRepository().StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{
			projectID: {{
				ID: logID, ProjectID: projectID, Timestamp: at, Level: logs_core.LogLevelError,
				Message: "checkout failed", Fields: map[string]any{"service.name": "checkout"},
			}},
		}))
		require.NoError(t, logs_core.GetLogCoreRepository().ForceFlush())
		require.NoError(t, spans_core.GetSpanCoreRepository().StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{
			projectID: {{
				ID: uuid.New(), ProjectID: projectID, TraceID: traceID, SpanID: spanID,
				Name: "POST /charge", ServiceName: "payments", Kind: spans_core.SpanKindServer,
				StartTime: at, EndTime: at.Add(10 * time.Millisecond), StatusCode: spans_core.StatusCodeError,
			}},
		}))
		require.NoError(t, spans_core.GetSpanCoreRepository().ForceFlush())
	}
	store(longAgo, uuid.New(), "trace-long-ago", "span-long-ago")
	segmentRepo := &segments.SegmentRepository{}
	removed := 0
	for _, stream := range []string{"logs", "spans"} {
		records, err := segmentRepo.ListByProject(projectID, stream)
		require.NoError(t, err)
		for _, record := range records {
			require.NoError(t, os.Remove(record.Path))
			removed++
		}
	}
	require.Equal(t, 2, removed)
	logIDs := []uuid.UUID{uuid.New(), uuid.New()}
	store(now, logIDs[0], "trace-a", "span-a")
	store(now.Add(3*time.Second), logIDs[1], "trace-b", "span-b")

	session := &correlation_core.IncidentSession{
		ProjectID: projectID, ServiceName: "checkout", WindowStart: now, WindowEnd: now.Add(time.Minute),
		TriggerType: correlation_core.TriggerTypeTraceIDLink,
	}
	signals := []*correlation_core.IncidentSessionSignal{
		{SignalType: correlation_core.SignalTypeLog, SignalRef: correlation_core.SignalRefLog(logIDs[0].String()),
			OccurredAt: now},
		{SignalType: correlation_core.SignalTypeLog, SignalRef: correlation_core.SignalRefLog(logIDs[1].String()),
			OccurredAt: now.Add(3 * time.Second)},
		{SignalType: correlation_core.SignalTypeSpan, SignalRef: correlation_core.SignalRefSpan("trace-a", "span-a"),
			OccurredAt: now},
		{SignalType: correlation_core.SignalTypeSpan, SignalRef: correlation_core.SignalRefSpan("trace-b", "span-b"),
			OccurredAt: now.Add(3 * time.Second)},
		{SignalType: correlation_core.SignalTypeLog, SignalRef: correlation_core.SignalRefLog(uuid.New().String()),
			OccurredAt: now},
		{SignalType: correlation_core.SignalTypeSpan, SignalRef: correlation_core.SignalRefSpan("trace-a", "gone"),
			OccurredAt: now},
	}
	require.NoError(t, repo.CreateSession(session, signals))

	detail, err := repo.GetSessionDetail(context.Background(), projectID, session.ID)
	require.NoError(t, err)
	require.Len(t, detail.Signals, 6)
	available := 0
	for _, signal := range detail.Signals {
		if signal.Available {
			available++
		}
	}
	require.Equal(t, 4, available, "both logs and both spans, not the missing two")
}

// Signals days apart are looked up in several reads, and all come back.
func Test_GetSessionDetail_WhenSignalsAreDaysApart_FindsThemAll(t *testing.T) {
	projectID := createTestProject(t)
	repo := correlation_repository.New()
	now := time.Now().UTC().Truncate(time.Millisecond)
	var signals []*correlation_core.IncidentSessionSignal
	for i := range 3 {
		at := now.Add(-time.Duration(i) * 20 * time.Hour)
		logID, spanID := uuid.New(), uuid.NewString()
		require.NoError(t, logs_core.GetLogCoreRepository().StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{
			projectID: {{ID: logID, ProjectID: projectID, Timestamp: at, Level: logs_core.LogLevelError, Message: "failed"}},
		}))
		require.NoError(t, spans_core.GetSpanCoreRepository().StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{
			projectID: {{
				ID: uuid.New(), ProjectID: projectID, TraceID: "trace-days", SpanID: spanID, Name: "handle",
				ServiceName: "payments", Kind: spans_core.SpanKindServer, StartTime: at, EndTime: at,
				StatusCode: spans_core.StatusCodeError,
			}},
		}))
		signals = append(signals,
			&correlation_core.IncidentSessionSignal{SignalType: correlation_core.SignalTypeLog,
				SignalRef: correlation_core.SignalRefLog(logID.String()), OccurredAt: at},
			&correlation_core.IncidentSessionSignal{SignalType: correlation_core.SignalTypeSpan,
				SignalRef: correlation_core.SignalRefSpan("trace-days", spanID), OccurredAt: at})
	}
	require.NoError(t, logs_core.GetLogCoreRepository().ForceFlush())
	require.NoError(t, spans_core.GetSpanCoreRepository().ForceFlush())
	session := monitorSession(projectID, now)
	require.NoError(t, repo.CreateSession(session, signals))

	detail, err := repo.GetSessionDetail(context.Background(), projectID, session.ID)

	require.NoError(t, err)
	require.Len(t, detail.Signals, 6)
	for _, signal := range detail.Signals {
		require.True(t, signal.Available, "%s at %s", signal.SignalType, signal.OccurredAt)
	}
}

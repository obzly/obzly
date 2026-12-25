package rum_usage

import (
	"context"
	"sync"
	"testing"
	"time"

	"obzly/internal/cache"
	rum_core "obzly/internal/features/rum/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_Counter_ReplicasShareTheDaysTotal(t *testing.T) {
	app := uuid.New()
	first, second := NewCounter(), NewCounter()

	first.Accepted(app, 600)
	first.Refused(app, 3)
	first.Flush()
	assert.False(t, second.Reached(app, 1000), "nothing known of the others yet")
	second.Accepted(app, 400)
	assert.False(t, second.Reached(app, 1000))
	second.Flush()

	assert.True(t, second.Reached(app, 1000))
	assert.False(t, second.Reached(app, 1001))
	assert.False(t, first.Reached(app, 1000), "until its next flush")

	usage := Read(context.Background(), []uuid.UUID{app, uuid.New()})
	require.Len(t, usage, 1, "an app without events is left out")
	assert.EqualValues(t, 1000, usage[app].EventsToday)
	assert.EqualValues(t, 3, usage[app].RefusedToday)
	require.NotNil(t, usage[app].LastEventAt)
	assert.WithinDuration(t, time.Now().UTC(), *usage[app].LastEventAt, 10*time.Second)
}

func Test_Counter_ReplicasShareTheDaysBytes(t *testing.T) {
	app := uuid.New()
	const limit = 1000
	first, second := NewCounter(), NewCounter()
	first.AcceptedBytes(app, limit*rum_core.DailyBytesPerEvent-1)
	assert.False(t, first.Reached(app, limit))
	first.Flush()
	assert.False(t, first.Reached(app, limit))

	second.AcceptedBytes(app, 1)
	assert.False(t, second.Reached(app, limit), "nothing known of the others yet")
	second.Flush()
	assert.True(t, second.Reached(app, limit))
	assert.False(t, second.Reached(app, limit+1))

	restore := cache.GetBreaker().HoldOpen()
	defer restore()
	first.AcceptedBytes(app, 1)
	first.Flush()
	assert.True(t, first.Reached(app, limit), "kept while Valkey is down")
}

func Test_Counter_OnlyRefusals_LeaveNoLastEvent(t *testing.T) {
	app := uuid.New()
	counter := NewCounter()
	counter.Refused(app, 2)
	counter.Flush()

	usage := Read(context.Background(), []uuid.UUID{app})
	assert.EqualValues(t, 2, usage[app].RefusedToday)
	assert.Nil(t, usage[app].LastEventAt)
}

func Test_Counter_WhenValkeyIsDown_CountsItselfAndSendsLater(t *testing.T) {
	app := uuid.New()
	counter := NewCounter()
	restore := cache.GetBreaker().HoldOpen()
	counter.Accepted(app, 1500)
	counter.Flush()
	counter.Flush()

	assert.True(t, counter.Reached(app, 1500))
	assert.False(t, counter.Reached(app, 1501), "never counted twice")
	assert.Empty(t, Read(context.Background(), []uuid.UUID{app}))

	restore()
	counter.Flush()
	assert.EqualValues(t, 1500, Read(context.Background(), []uuid.UUID{app})[app].EventsToday)
	assert.True(t, counter.Reached(app, 1500))
	assert.False(t, counter.Reached(app, 1501))
}

func Test_Counter_NewUTCDay_StartsAtZeroAndForgetsTheOldOne(t *testing.T) {
	app := uuid.New()
	now := time.Now().UTC()
	counter := NewCounter()
	counter.now = func() time.Time { return now }
	counter.Accepted(app, 1000)
	assert.True(t, counter.Reached(app, 1000))

	now = now.Add(24 * time.Hour)
	assert.False(t, counter.Reached(app, 1000))
	counter.Flush()
	counter.Flush()
	assert.Empty(t, counter.days)
	assert.EqualValues(t, 1000, Read(context.Background(), []uuid.UUID{app})[app].EventsToday,
		"yesterday's events are counted under yesterday")
}

func Test_Counter_ConcurrentAddsAndFlushes_LoseNothing(t *testing.T) {
	app := uuid.New()
	counter := NewCounter()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 200 {
				counter.Accepted(app, 1)
				if i%50 == 0 {
					counter.Flush()
				}
			}
		})
	}
	wg.Wait()
	counter.Flush()
	assert.EqualValues(t, 1600, Read(context.Background(), []uuid.UUID{app})[app].EventsToday)
}

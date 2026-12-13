package metrics_promql

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"obzly/internal/storage/segments"

	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeQuery returns err from Exec and records Close.
type fakeQuery struct {
	promql.Query
	err    error
	closed bool
}

func (f *fakeQuery) Exec(context.Context) *promql.Result { return &promql.Result{Err: f.err} }

func (f *fakeQuery) Close() { f.closed = true }

var errStale = fmt.Errorf("expanding series: %w", segments.ErrStaleSegments)

func Test_ReplanningQuery_StaleSegmentsOnExec_PlansAndRunsOnceMore(t *testing.T) {
	first, second := &fakeQuery{err: errStale}, &fakeQuery{}
	plans := []*fakeQuery{first, second}
	built := 0
	query, err := newReplanningQuery(func() (promql.Query, error) {
		built++
		return plans[built-1], nil
	})
	require.NoError(t, err)

	result := query.Exec(context.Background())

	require.NoError(t, result.Err)
	assert.Equal(t, 2, built)
	assert.True(t, first.closed, "the stale plan is closed")
}

func Test_ReplanningQuery_StaleAgain_ReturnsTheErrorAfterOneReplan(t *testing.T) {
	built := 0
	query, err := newReplanningQuery(func() (promql.Query, error) {
		built++
		return &fakeQuery{err: errStale}, nil
	})
	require.NoError(t, err)

	result := query.Exec(context.Background())

	require.ErrorIs(t, result.Err, segments.ErrStaleSegments)
	assert.Equal(t, 2, built)
}

func Test_ReplanningQuery_StalePushdown_PlansOnceMore(t *testing.T) {
	built := 0
	query, err := newReplanningQuery(func() (promql.Query, error) {
		built++
		if built == 1 {
			return nil, &StorageError{Err: errStale}
		}
		return &fakeQuery{err: errStale}, nil
	})
	require.NoError(t, err)

	result := query.Exec(context.Background())

	require.ErrorIs(t, result.Err, segments.ErrStaleSegments, "planned again once already: no third plan")
	assert.Equal(t, 2, built)
}

func Test_ReplanningQuery_OtherErrors_AreNotReplanned(t *testing.T) {
	built := 0
	query, err := newReplanningQuery(func() (promql.Query, error) {
		built++
		return &fakeQuery{err: errors.New("bad expression")}, nil
	})
	require.NoError(t, err)

	result := query.Exec(context.Background())

	require.EqualError(t, result.Err, "bad expression")
	assert.Equal(t, 1, built)
}

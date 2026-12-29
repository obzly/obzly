package correlation_repository

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// One lookup covers at most 6 hours and 100 signals, so an incident of days
// is never read as one range.
func Test_LookupChunks_WhenSignalsAreFarApartOrMany_SplitsTheLookups(t *testing.T) {
	start := time.Now().UTC()
	var rows []signalRow
	at := map[string][]int{}
	add := func(offset time.Duration) {
		at["log-"+strconv.Itoa(len(rows))] = []int{len(rows)}
		rows = append(rows, signalRow{OccurredAt: start.Add(offset)})
	}
	for i := range 150 {
		add(time.Duration(i) * time.Second)
	}
	add(30 * time.Hour) // far after
	add(31 * time.Hour)
	add(37 * time.Hour) // over 6 h from the one that began its lookup

	chunks := lookupChunks(rows, at)

	var sizes []int
	for _, chunk := range chunks {
		sizes = append(sizes, len(chunk))
		from, to := rows[at[chunk[0]][0]].OccurredAt, rows[at[chunk[len(chunk)-1]][0]].OccurredAt
		require.LessOrEqual(t, to.Sub(from), maxLookupSpan)
	}
	require.Equal(t, []int{100, 50, 2, 1}, sizes)
	require.Empty(t, lookupChunks(nil, map[string][]int{}))
}

// SetDetailLookupLimit sets the time a session's detail searches for its
// signals, until the test ends.
func SetDetailLookupLimit(t *testing.T, limit time.Duration) {
	previous := detailLookupLimit
	detailLookupLimit = limit
	t.Cleanup(func() { detailLookupLimit = previous })
}

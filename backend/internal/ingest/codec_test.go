package ingest_test

import (
	"math"
	"strings"
	"testing"

	"obzly/internal/broker"
	"obzly/internal/ingest"
	"obzly/internal/ingest/ingesttest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_KeepPublishable_LeavesOutOnlyWhatTheBrokerCannotTake(t *testing.T) {
	client := ingesttest.StartBroker(t, 64<<20)
	largest := strings.Repeat("x", broker.MaxIngestItem-2)
	escaped := strings.Repeat("\x01", broker.MaxIngestItem/3) // six bytes each in JSON

	kept, encoded, refused := ingest.KeepPublishable([]any{"a", largest, largest + "x", escaped, math.NaN(), "b"})

	require.Equal(t, []any{"a", largest, "b"}, kept)
	require.Equal(t, 3, refused)
	require.NoError(t, ingest.PublishEncoded(client, broker.SignalLogs, uuid.New(), kept, encoded))
	require.EqualValues(t, 3, ingesttest.StreamMessages(t, client, broker.SignalLogs))
	require.NoError(t, ingest.PublishEncoded(client, broker.SignalLogs, uuid.New(), []any{}, nil), "nothing left")
}

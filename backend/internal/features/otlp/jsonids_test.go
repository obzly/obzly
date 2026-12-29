package otlp

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_JSONIDs_OfAnUnexpectedForm_StayAsTheyAre(t *testing.T) {
	for _, id := range [][]byte{
		nil, {}, {1}, make([]byte, traceIDSize), make([]byte, spanIDSize), []byte(strings.Repeat("z", 24)),
		make([]byte, 1000),
	} {
		require.Equal(t, id, JSONTraceID(id))
		require.Equal(t, id, JSONSpanID(id))
	}
	hexTrace, err := base64.StdEncoding.DecodeString("5b8efff798038103d269b633813fc60c")
	require.NoError(t, err)
	require.Len(t, JSONTraceID(hexTrace), traceIDSize)
	require.Equal(t, hexTrace, JSONSpanID(hexTrace))
}

package logger

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_New_WritesTheLevelAndAnRFC3339TimeInUTC(t *testing.T) {
	var out bytes.Buffer
	log := New(&out)
	zone := time.FixedZone("UTC+5:30", 5*3600+30*60)
	at := time.Date(2026, 1, 2, 3, 4, 5, 6_000_000, zone)

	record := slog.NewRecord(at, slog.LevelWarn, "disk is filling up", 0)
	require.NoError(t, log.Handler().Handle(t.Context(), record))
	require.Equal(t, "time=2026-01-01T21:34:05.006Z level=WARN msg=\"disk is filling up\"\n", out.String())

	out.Reset()
	log.Error("failed")
	require.True(t, strings.HasPrefix(out.String(), "time="))
	require.Contains(t, out.String(), " level=ERROR msg=failed")
}

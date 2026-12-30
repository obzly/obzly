package mcp_server

import (
	"encoding/json"
	"net/http"
	"testing"

	logs_core "obzly/internal/features/logs/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// explain_logs names the messages behind a dip, and says when the newest logs
// are missing from the counts.
func Test_RenderExplainLogs_NamesTheMessagesAndWhatIsMissing(t *testing.T) {
	raw, err := json.Marshal(logs_core.ExplainResponseDTO{
		CurrentTotal: 120, BaselineTotal: 400, Shrank: true, Incomplete: true,
		Fields: []logs_core.ExplainFieldDTO{{Field: "service_name", Value: "jobs", Current: 20, Baseline: 300}},
		Patterns: []logs_core.PatternChangeDTO{{
			Hash: "p4", Pattern: "job <num> finished", Current: 20, Baseline: 300, Change: logs_core.PatternChangeDrop,
		}},
	})
	require.NoError(t, err)

	rendered, err := renderExplainLogs(queryHandle{Args: json.RawMessage(`{}`)}, raw)
	require.NoError(t, err)

	encoded, err := json.Marshal(rendered)
	require.NoError(t, err)
	var result struct {
		Shrank, Incomplete bool
		Patterns           []struct {
			Pattern, Change   string
			Current, Baseline int64
		}
	}
	require.NoError(t, json.Unmarshal(encoded, &result))
	assert.True(t, result.Shrank)
	assert.True(t, result.Incomplete)
	require.Len(t, result.Patterns, 1)
	assert.Equal(t, "job <num> finished", result.Patterns[0].Pattern)
	assert.EqualValues(t, 300, result.Patterns[0].Baseline)
}

// log_patterns reads every log, so for long windows it points to the tool
// that reads the per-minute counts.
func Test_LogPatternsDescription_PointsToTrendsForLongWindows(t *testing.T) {
	session := connectInMemory(t, newServer(http.NotFoundHandler(), false, "test"))
	tools, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tool := range tools.Tools {
		if tool.Name == "log_patterns" {
			assert.Contains(t, tool.Description, "log_pattern_trends")
			return
		}
	}
	t.Fatal("log_patterns is not listed")
}

// log_volume called lines without a service name "other", and an answer of an
// older Site has none of the newer fields.
func Test_RenderLogVolume_NamesLinesWithoutAService(t *testing.T) {
	usual := 40.0
	raw, err := json.Marshal(logs_core.VolumeResponseDTO{
		Services:    []logs_core.VolumeSeriesDTO{{Counts: []int64{9}, Total: 9}},
		TopServices: []logs_core.VolumeServiceDTO{{Total: 9}},
		Noisy: []logs_core.NoisyPatternDTO{
			{Hash: "p1", PerDay: 5, UsualPerDay: &usual}, {Hash: "p2", Workload: "checkout"},
		},
	})
	require.NoError(t, err)

	encode := func(raw []byte) string {
		rendered, err := renderLogVolume(queryHandle{}, raw)
		require.NoError(t, err)
		encoded, err := json.Marshal(rendered)
		require.NoError(t, err)
		return string(encoded)
	}
	encoded := encode(raw)
	var result struct {
		Services, TopServices []struct{ Name string }
		NoisyPatterns         []struct {
			Service, Workload string
			UsualPerDay       *float64
		}
	}
	require.NoError(t, json.Unmarshal([]byte(encoded), &result))
	assert.Equal(t, "(no service)", result.Services[0].Name)
	assert.Equal(t, "(no service)", result.TopServices[0].Name)
	assert.Equal(t, "(no service)", result.NoisyPatterns[0].Service)
	assert.InDelta(t, 40, *result.NoisyPatterns[0].UsualPerDay, 0)
	assert.Equal(t, "checkout", result.NoisyPatterns[1].Workload)
	assert.Empty(t, result.NoisyPatterns[1].Service)

	assert.NotContains(t, encode([]byte(`{"services":[],"noisy":[{"hash":"p1","service":"web"}]}`)), "usualPerDay")
}

package mcp_server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ApplyPanelVariables_UnsetVariableMeansAll(t *testing.T) {
	const service = `{"type":"condition","condition":{"field":"service_name","operator":"equals","value":"aws-waf"}}`
	const saved = `{"query":{"type":"logical","logic":{"operator":"and","children":[` + service +
		`,{"type":"condition","condition":{"field":"webaclId","operator":"equals","value":"${webacl}"}}]}}}`
	known := map[string]bool{"webacl": true}
	apply := func(values map[string]string, known map[string]bool) string {
		var panel map[string]any
		require.NoError(t, json.Unmarshal([]byte(saved), &panel))
		applyPanelVariables(panel, values, known)
		encoded, err := json.Marshal(panel)
		require.NoError(t, err)
		return string(encoded)
	}

	assert.JSONEq(t, `{"query":`+service+`}`, apply(nil, known))
	assert.Contains(t, apply(map[string]string{"webacl": `x' OR "1`}, known), `"value":"x' OR \"1"`)
	assert.JSONEq(t, saved, apply(nil, nil), "not a variable of the dashboard")
}

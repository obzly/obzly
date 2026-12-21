package config

import (
	"testing"

	"github.com/ilyakaznacheev/cleanenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every variable of this type is read through cleanenv here, as at startup.
func Test_ReadEnv_SwitchesOnByDefault_TurnOffWithFalse(t *testing.T) {
	names := []string{"QUERY_PARTIAL_DOWNLOADS", "CONTROL_PLANE_LINK_BY_EMAIL", "UPDATE_CHECK"}
	read := func(value string) []bool {
		t.Helper()
		for _, name := range names {
			t.Setenv(name, value)
		}
		var env struct {
			Partial OnUnlessFalse `env:"QUERY_PARTIAL_DOWNLOADS"`
			Link    OnUnlessFalse `env:"CONTROL_PLANE_LINK_BY_EMAIL"`
			Update  OnUnlessFalse `env:"UPDATE_CHECK"`
		}
		require.NoError(t, cleanenv.ReadEnv(&env))
		return []bool{env.Partial.On(), env.Link.On(), env.Update.On()}
	}

	assert.Equal(t, []bool{false, false, false}, read("false"))
	assert.Equal(t, []bool{true, true, true}, read("true"))
	assert.Equal(t, []bool{true, true, true}, read(""))
	assert.True(t, OnUnlessFalse("").On(), "unset")
	assert.Error(t, new(OnUnlessFalse).SetValue("maybe"))
}

// The whole config must accept every boolean it documents.
func Test_EnvVariables_HasNoFieldCleanenvCannotRead(t *testing.T) {
	for _, name := range []string{"QUERY_PARTIAL_DOWNLOADS", "CONTROL_PLANE_LINK_BY_EMAIL", "UPDATE_CHECK"} {
		t.Setenv(name, "false")
	}
	t.Setenv("VALKEY_IS_SSL", "false")
	var read EnvVariables
	err := cleanenv.ReadEnv(&read)
	if err != nil {
		assert.NotContains(t, err.Error(), "unsupported type")
		return
	}
	assert.False(t, read.UpdateCheckEnabled())
	assert.False(t, read.LinkByEmail())
	assert.False(t, read.QueryPartialDownloads.On())
}

// JSON messages are stored as sent unless INGEST_COMPACT_JSON_MESSAGES=false.
func Test_IngestCompactJSONMessages_OnUnlessFalse(t *testing.T) {
	var unset EnvVariables
	assert.True(t, unset.IngestCompactJSONMessages.On())

	t.Setenv("INGEST_COMPACT_JSON_MESSAGES", "false")
	var env struct {
		Compact OnUnlessFalse `env:"INGEST_COMPACT_JSON_MESSAGES"`
	}
	require.NoError(t, cleanenv.ReadEnv(&env))
	assert.False(t, env.Compact.On())
}

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ParseRumPublicHosts_NamesWithoutPortAndCase(t *testing.T) {
	hosts, err := ParseRumPublicHosts(" RUM.example.com:8443, rum2.example.com. ,,", "https://obzly.example.com")

	require.NoError(t, err)
	assert.Equal(t, []string{"rum.example.com", "rum2.example.com"}, hosts)
}

func Test_ParseRumPublicHosts_Empty_IsOff(t *testing.T) {
	hosts, err := ParseRumPublicHosts("  ", "")

	require.NoError(t, err)
	assert.Empty(t, hosts)
}

// A value that never matches would leave the host open without anyone noticing.
func Test_ParseRumPublicHosts_WhatCouldNotMatch_IsAnError(t *testing.T) {
	for _, raw := range []string{
		"https://rum.example.com", "rum.example.com/rum", "*.example.com", "rum example.com", "-rum.example.com",
	} {
		_, err := ParseRumPublicHosts(raw, "")
		assert.Error(t, err, raw)
	}
}

func Test_ParseRumPublicHosts_TheSignInHost_IsAnError(t *testing.T) {
	_, err := ParseRumPublicHosts("rum.example.com,Obzly.example.com:443", "https://obzly.example.com")

	assert.ErrorContains(t, err, "PUBLIC_URL")
}

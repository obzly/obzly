package main

import (
	"bytes"
	"testing"
	"time"

	users_repositories "obzly/internal/features/users/repositories"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ParseRotateMasterSecret_RejectsFlagsThatDontGoTogether(t *testing.T) {
	options, err := parseRotateMasterSecret(nil, &bytes.Buffer{})
	require.NoError(t, err)
	assert.Equal(t, rotateMasterSecretOptions{Settle: users_repositories.MasterKeySettleTime}, options)

	options, err = parseRotateMasterSecret([]string{"--retire", "--force"}, &bytes.Buffer{})
	require.NoError(t, err)
	assert.True(t, options.Retire)
	assert.True(t, options.Force)

	options, err = parseRotateMasterSecret([]string{"--settle=0s"}, &bytes.Buffer{})
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), options.Settle)

	for _, args := range [][]string{
		{"--force"},
		{"--status", "--retire"},
		{"--settle=-1s"},
		{"now"},
		{"--unknown"},
	} {
		_, err := parseRotateMasterSecret(args, &bytes.Buffer{})
		assert.Error(t, err, "%v", args)
	}
}

func Test_PrintMasterKeyStatus_ShowsKeysNotSecrets(t *testing.T) {
	activated := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	var output bytes.Buffer
	printMasterKeyStatus(&output, &users_repositories.MasterKeyStatus{
		Keys: []users_repositories.MasterKeyInfo{
			{ID: "0123456789abcdef", Active: true, Available: true, Source: "environment", ActivatedAt: &activated,
				StoredValues: 7},
			{ID: "fedcba9876543210", Legacy: true, Available: true, Source: "database", StoredValues: 2},
		},
		PendingValues: 2,
	})
	text := output.String()
	assert.Contains(t, text, "0123456789abcdef  active")
	assert.Contains(t, text, "decrypt and verify only (original)")
	assert.Contains(t, text, "2 stored values are not on the active key yet")
}

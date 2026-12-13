package storage

import (
	"testing"

	"obzly/internal/config"

	"github.com/stretchr/testify/require"
)

// A query executor without a reachable Postgres gets an error, and can connect later.
func Test_OpenDb_WhenUnreachable_ReturnsAnErrorThenRetries(t *testing.T) {
	opened := db
	db = nil
	t.Cleanup(func() { db = opened })

	_, err := openDb("host=127.0.0.1 port=1 user=x dbname=x sslmode=disable connect_timeout=1")
	require.Error(t, err)

	database, err := openDb(config.GetEnv().DatabaseDsn)
	require.NoError(t, err)
	require.NotNil(t, database)
}

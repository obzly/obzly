package storage

import (
	"testing"
	"time"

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

// Every connection gets the statement timeout and the pool its limits; a
// timeout in the DSN itself wins.
func Test_Connect_SetsPoolLimitsAndStatementTimeout(t *testing.T) {
	dsn := config.GetEnv().DatabaseDsn
	database, err := connect(dsn, poolSettings{
		maxOpen: 3, maxIdle: 2, maxLifetime: time.Minute, maxIdled: 10 * time.Second,
		statementTimeout: 7 * time.Second,
	})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	var timeout string
	require.NoError(t, database.Raw("SHOW statement_timeout").Scan(&timeout).Error)
	require.Equal(t, "7s", timeout)
	require.Equal(t, 3, sqlDB.Stats().MaxOpenConnections)

	short, err := connect(dsn, poolSettings{maxOpen: 1, maxIdle: 1, statementTimeout: 100 * time.Millisecond})
	require.NoError(t, err)
	shortDB, err := short.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = shortDB.Close() })
	require.ErrorContains(t, short.Exec("SELECT pg_sleep(2)").Error, "statement timeout")

	own, err := connect(dsn+" statement_timeout=9000", poolSettings{maxOpen: 1, maxIdle: 1, statementTimeout: 7 * time.Second})
	require.NoError(t, err)
	ownDB, err := own.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ownDB.Close() })
	require.NoError(t, own.Raw("SHOW statement_timeout").Scan(&timeout).Error)
	require.Equal(t, "9s", timeout)
}

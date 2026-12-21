package storage

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"obzly/internal/config"
	"obzly/internal/util/logger"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"
)

// poolSettings is one process's Postgres pool (config DATABASE_*).
type poolSettings struct {
	maxOpen, maxIdle      int
	maxLifetime, maxIdled time.Duration
	// statementTimeout is set on each new connection; 0 leaves the server's.
	statementTimeout time.Duration
}

var log = logger.GetLogger()

var (
	db   *gorm.DB
	dbMu sync.Mutex
)

// GetDb is the process's Postgres handle, opened on first use; a process that can't open
// it exits.
func GetDb() *gorm.DB {
	database, err := OpenDb()
	if err != nil {
		log.Error("error on connecting to database", "error", err)
		os.Exit(1)
	}
	return database
}

// OpenDb is GetDb for a process that runs without Postgres (a query executor): a failure
// is returned, and the next call tries again.
func OpenDb() (*gorm.DB, error) {
	return openDb(config.GetEnv().DatabaseDsn)
}

func openDb(dsn string) (*gorm.DB, error) {
	dbMu.Lock()
	defer dbMu.Unlock()
	if db != nil {
		return db, nil
	}
	log.Info("Connection to database...")
	database, err := connect(dsn, poolSettingsFromEnv())
	if err != nil {
		return nil, err
	}

	db = database
	log.Info("Main database connected successfully!")
	return db, nil
}

func poolSettingsFromEnv() poolSettings {
	env := config.GetEnv()
	return poolSettings{
		maxOpen:          env.DatabaseMaxOpenConns,
		maxIdle:          env.DatabaseMaxIdleConns,
		maxLifetime:      time.Duration(env.DatabaseConnMaxLifetimeSeconds) * time.Second,
		maxIdled:         time.Duration(env.DatabaseConnMaxIdleSeconds) * time.Second,
		statementTimeout: env.DatabaseStatementTimeout,
	}
}

func connect(dsn string, settings poolSettings) (*gorm.DB, error) {
	dialector := postgres.Open(dsn)
	if settings.statementTimeout > 0 && !dsnSetsStatementTimeout(dsn) {
		// SET after connecting rather than a startup parameter: PgBouncer
		// refuses startup parameters it doesn't know.
		setting := fmt.Sprintf("SET statement_timeout = %d", settings.statementTimeout.Milliseconds())
		setTimeout := func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, setting)
			return err
		}
		dialector = postgres.New(postgres.Config{
			DSN:          dsn,
			OptionOpenDB: []stdlib.OptionOpenDB{stdlib.OptionAfterConnect(setTimeout)},
		})
	}
	database, err := gorm.Open(dialector, &gorm.Config{
		Logger: gormLogger.Default.LogMode(gormLogger.Silent),
	})
	if err != nil {
		return nil, err
	}
	sqlDB, err := database.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(settings.maxOpen)
	sqlDB.SetMaxIdleConns(settings.maxIdle)
	sqlDB.SetConnMaxLifetime(settings.maxLifetime)
	sqlDB.SetConnMaxIdleTime(settings.maxIdled)
	return database, nil
}

// dsnSetsStatementTimeout: a timeout in the DSN itself (a parameter or
// options=-c statement_timeout=...) wins over DATABASE_STATEMENT_TIMEOUT_SECONDS.
func dsnSetsStatementTimeout(dsn string) bool {
	parsed, err := pgx.ParseConfig(dsn)
	if err != nil {
		return false
	}
	if _, ok := parsed.RuntimeParams["statement_timeout"]; ok {
		return true
	}
	return strings.Contains(parsed.RuntimeParams["options"], "statement_timeout")
}

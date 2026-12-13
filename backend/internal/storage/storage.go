package storage

import (
	"obzly/internal/config"
	"obzly/internal/util/logger"
	"os"
	"sync"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"
)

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
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: gormLogger.Default.LogMode(gormLogger.Silent),
	})
	if err != nil {
		return nil, err
	}
	sqlDB, err := database.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(20)
	sqlDB.SetMaxIdleConns(20)

	db = database
	log.Info("Main database connected successfully!")
	return db, nil
}

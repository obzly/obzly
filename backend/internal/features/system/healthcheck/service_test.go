package system_healthcheck

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"obzly/internal/config"
	"obzly/internal/features/disk"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func Test_Probes_WhenDatabaseIsDown_OnlyHealthFails(t *testing.T) {
	db := openOwnDb(t)
	router := routerOn(db)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	health := get(router, "/api/v1/system/health")
	assert.Equal(t, http.StatusServiceUnavailable, health.Code)
	assert.JSONEq(t, `{"status":"the database does not answer"}`, health.Body.String())
	assert.Equal(t, http.StatusOK, get(router, "/api/v1/system/ready").Code)
	assert.Equal(t, http.StatusOK, get(router, "/api/v1/system/live").Code)
}

// A database that hangs: every probe gets its answer after about one timeout,
// and together they ask once.
func Test_CheckHealth_WhenDatabaseHangs_CallersShareOneTimedOutQuestion(t *testing.T) {
	db := openOwnDb(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	held, err := sqlDB.Conn(t.Context())
	require.NoError(t, err)
	router := routerOn(db)

	start := time.Now().UTC()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			assert.Equal(t, http.StatusServiceUnavailable, get(router, "/api/v1/system/health").Code)
		})
	}
	wg.Wait()

	assert.Less(t, time.Since(start), 2*databaseCheckTimeout)
	assert.EqualValues(t, 1, sqlDB.Stats().WaitCount, "one question for all callers")
	require.NoError(t, held.Close())
}

func Test_CheckHealth_WhenDatabaseComesBack_PassesOnceTheAnswerExpires(t *testing.T) {
	check := &databaseCheck{getDb: func() *gorm.DB { return openOwnDb(t) }}
	check.checkedAt, check.err = time.Now().UTC(), errDatabaseUnavailable
	require.ErrorIs(t, check.check(), errDatabaseUnavailable, "still the shared answer")

	check.checkedAt = time.Now().UTC().Add(-databaseCheckTTL)
	require.NoError(t, check.check())
}

// openOwnDb is a pool of the test's own, to break without breaking the shared one.
func openOwnDb(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open(config.GetEnv().DatabaseDsn), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func routerOn(db *gorm.DB) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	service := &HealthcheckService{disk.GetDiskService(), &databaseCheck{getDb: func() *gorm.DB { return db }}}
	(&HealthcheckController{service}).RegisterRoutes(router.Group("/api/v1"))
	return router
}

func get(router *gin.Engine, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder
}

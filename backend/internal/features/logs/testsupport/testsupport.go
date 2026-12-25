// Package logs_testsupport wires a real LogParquetStore into logs_core for
// test binaries, as cmd/main.go does at startup; without it
// logs_core.GetLogCoreRepository() panics. Call SetupRepository from TestMain
// in any package whose tests touch log storage.
package logs_testsupport

import (
	"fmt"
	"os"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_parquetstore "obzly/internal/features/logs/parquetstore"
)

func SetupRepository() {
	dataDir, err := os.MkdirTemp("", "obzly-test-logs-*")
	if err != nil {
		panic(fmt.Sprintf("logs_testsupport: failed to create temp data dir: %v", err))
	}

	repository, err := logs_parquetstore.New(dataDir)
	if err != nil {
		panic(fmt.Sprintf("logs_testsupport: failed to create log repository: %v", err))
	}

	logs_core.SetRepository(repository)
	// Tests seed logs at any time; none of them is from before a pattern
	// version unless a test pins one.
	logs_core.SetPatternVersionSinceForTest(time.Time{})

	aiRepository, err := logs_parquetstore.New(dataDir, logs_parquetstore.WithStream(logs_core.StreamAILogs))
	if err != nil {
		panic(fmt.Sprintf("logs_testsupport: failed to create AI log repository: %v", err))
	}

	logs_core.SetAIRepository(aiRepository)

	contentRepository, err := logs_parquetstore.New(dataDir, logs_parquetstore.WithStream(logs_core.StreamAIContent))
	if err != nil {
		panic(fmt.Sprintf("logs_testsupport: failed to create AI content repository: %v", err))
	}

	logs_core.SetAIContentRepository(contentRepository)

	rumRepository, err := logs_parquetstore.New(dataDir, logs_parquetstore.WithStream(logs_core.StreamRUM))
	if err != nil {
		panic(fmt.Sprintf("logs_testsupport: failed to create RUM repository: %v", err))
	}

	logs_core.SetRUMRepository(rumRepository)
}

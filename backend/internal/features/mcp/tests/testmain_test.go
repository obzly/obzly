package mcp_server_tests

import (
	"os"
	"testing"

	access_tokens "obzly/internal/features/access_tokens"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	logs_testsupport "obzly/internal/features/logs/testsupport"
	metrics_testsupport "obzly/internal/features/metrics/testsupport"
	spans_testsupport "obzly/internal/features/spans/testsupport"
)

func TestMain(m *testing.M) {
	logs_testsupport.SetupRepository()
	spans_testsupport.SetupRepository()
	metrics_testsupport.SetupRepository()
	jobsDir, err := os.MkdirTemp("", "obzly-mcp-jobs-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(jobsDir) }()
	logs_queryjobs.SetUp(jobsDir, nil)
	// Off by default (MCP_WRITE_ENABLED); the write tests turn it on here.
	access_tokens.SetWriteEnabled(true)
	code := m.Run()
	_ = os.RemoveAll(jobsDir)
	os.Exit(code)
}

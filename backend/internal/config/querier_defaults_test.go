package config

import (
	"runtime"
	"testing"
)

// GOMAXPROCS follows the container's CPU limit; NumCPU is the node's cores,
// which let a 2-CPU querier run a fragment per node core.
func Test_ApplyQuerierDefaults_SlotsAndThreadsFollowGOMAXPROCS(t *testing.T) {
	previous := runtime.GOMAXPROCS(3)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })

	derived := EnvVariables{}
	applyQuerierDefaults(&derived)
	if derived.QuerierConcurrency != 3 || derived.QuerierThreads != 3 {
		t.Errorf("concurrency=%d threads=%d, want 3 and 3 (GOMAXPROCS)",
			derived.QuerierConcurrency, derived.QuerierThreads)
	}

	set := EnvVariables{QuerierConcurrency: 8, QuerierThreads: 4}
	applyQuerierDefaults(&set)
	if set.QuerierConcurrency != 8 || set.QuerierThreads != 4 {
		t.Errorf("concurrency=%d threads=%d, want the configured 8 and 4", set.QuerierConcurrency, set.QuerierThreads)
	}
}

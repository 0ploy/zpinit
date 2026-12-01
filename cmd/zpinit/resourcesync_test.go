package main

import (
	"testing"

	"github.com/0ploy/zpinit/internal/resources"
)

func snapCPU(n int) resources.Snapshot {
	return resources.Snapshot{CPUQuota: float64(n), CPUCount: n, MemoryBytes: 1 << 30}
}

// A commit that lands while a dispatch is running is dropped by the
// cap-1 subscription channel. The loop must pick it up from the
// watcher's current state instead of leaving the orchestrator one
// commit behind.
func TestSyncResources_AppliesCommitMadeDuringDispatch(t *testing.T) {
	latest := snapCPU(4)
	applied := snapCPU(8)
	var calls []resources.Change

	syncResources(
		func() resources.Snapshot { return latest },
		func() resources.Snapshot { return applied },
		func(c resources.Change) {
			calls = append(calls, c)
			applied = c.Snapshot
			if len(calls) == 1 {
				// The watcher commits again mid-dispatch, and memory
				// moves too.
				latest = resources.Snapshot{CPUQuota: 2, CPUCount: 2, MemoryBytes: 2 << 30}
			}
		},
	)

	if len(calls) != 2 {
		t.Fatalf("apply called %d times, want 2 (the dispatch plus the commit made during it)", len(calls))
	}
	if calls[1].Snapshot.CPUCount != 2 || calls[1].Snapshot.MemoryBytes != 2<<30 {
		t.Errorf("second dispatch = %+v, want the latest commit", calls[1].Snapshot)
	}
	// Dimensions are relative to what was applied, not to the commit
	// the watcher happened to make last.
	if got := calls[1].Dimensions; len(got) != 2 {
		t.Errorf("second dispatch dimensions = %v, want [cpu memory]", got)
	}
	if applied.CPUCount != 2 {
		t.Errorf("applied = %+v, want the latest commit", applied)
	}
}

func TestSyncResources_NoDeltaNoDispatch(t *testing.T) {
	called := false
	syncResources(
		func() resources.Snapshot { return snapCPU(4) },
		func() resources.Snapshot { return snapCPU(4) },
		func(resources.Change) { called = true },
	)
	if called {
		t.Error("apply called although the orchestrator already matches the watcher")
	}
}

// OnResourceChange declines during shutdown and a panic in it is
// recovered; either way nothing is applied. The loop must give up for
// this round instead of spinning in PID 1.
func TestSyncResources_StopsWhenApplyDoesNotTake(t *testing.T) {
	calls := 0
	syncResources(
		func() resources.Snapshot { return snapCPU(2) },
		func() resources.Snapshot { return snapCPU(8) },
		func(resources.Change) { calls++ },
	)
	if calls != 1 {
		t.Errorf("apply called %d times, want exactly 1", calls)
	}
}

package resources

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// These tests run inside a testing/synctest bubble (Go 1.25+): the
// `time` package is virtualized, so the debounce/poll durations below
// are simulated instantly and deterministically instead of burning
// real wall-clock. Time advances only when every goroutine in the
// bubble (the test and the watcher's poll loop) is durably blocked, so
// the "commit after debounce" and "no commit before debounce" orderings
// are exact rather than racing a real timer. Each test cancels the
// watcher's context before returning so the loop goroutine exits and
// the bubble drains cleanly.

func newTestRoots(t *testing.T) (cgroup, proc string) {
	t.Helper()
	cgroup = t.TempDir()
	proc = t.TempDir()
	t.Setenv("ZPINIT_CGROUP_ROOT", cgroup)
	t.Setenv("ZPINIT_PROC_ROOT", proc)
	return cgroup, proc
}

func writeCgroupV2(t *testing.T, cgroup string, quota, period int64, mem uint64) {
	t.Helper()
	q := "max"
	if quota > 0 {
		q = itoaInt(int(quota))
	}
	writeFile(t, filepath.Join(cgroup, "cpu.max"), q+" "+itoaInt(int(period))+"\n")
	m := "max"
	if mem > 0 {
		m = itoaInt(int(mem))
	}
	writeFile(t, filepath.Join(cgroup, "memory.max"), m+"\n")
}

func writeProc(t *testing.T, proc string, cpus int, memBytes uint64) {
	t.Helper()
	writeFile(t, filepath.Join(proc, "cpuinfo"), procCPUInfo(cpus))
	writeFile(t, filepath.Join(proc, "meminfo"), "MemTotal:       "+itoaInt(int(memBytes/1024))+" kB\n")
}

func itoaInt(n int) string {
	if n == 0 {
		return "0"
	}
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	var out []byte
	for n > 0 {
		out = append([]byte{byte('0' + n%10)}, out...)
		n /= 10
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

// newBubbleWatcher builds a Watcher with the platform cgroup notifier
// disabled. These tests run inside a testing/synctest bubble, and a
// goroutine parked on a real inotify read is not "durably blocked", so
// the bubble's virtual clock would never advance with the notifier
// live. Disabling it exercises the backstop-poll path — which drives
// the same observe() body an inotify wake does, so the debounce and
// commit behaviour under test is identical either way. The notifier's
// own behaviour is covered by TestInotifyNotifier_* on Linux.
func newBubbleWatcher(upAfter, downAfter time.Duration) *Watcher {
	w := NewWatcher(0, 0, upAfter, downAfter,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.notifier = nil
	return w
}

// primed is the baseline a caller holds when nothing moved since its
// own detection: the limits as they are right now.
func primed(w *Watcher) Snapshot {
	snap, _ := w.detect()
	return snap
}

// A watcher started lazily (by a reload, long after boot) is handed the
// orchestrator's boot-time snapshot. If the limits moved in between,
// the first observation must report that as a change. Start used to
// prime itself from a fresh detection, so the delta was swallowed: the
// service ran with 8 replicas in a 2-CPU container until the limits
// moved again.
func TestWatcher_StartReportsDriftFromBaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg, proc := newTestRoots(t)
		writeCgroupV2(t, cg, 200000, 100000, 1<<30) // now: 2 CPUs, 1 GiB
		writeProc(t, proc, 8, 16<<30)

		w := newBubbleWatcher(20*time.Millisecond, 50*time.Millisecond)
		// An hour: only the observation at start can see the drift.
		w.SetPollInterval(time.Hour)
		sub, _ := w.Subscribe()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stale := Snapshot{CPUQuota: 8, CPUCount: 8, MemoryBytes: 1 << 30, CgroupResolved: true}
		if !w.Start(ctx, stale) {
			t.Fatal("Start = false on first call")
		}
		if got := w.Current(); got.CPUCount != 8 {
			t.Fatalf("Current right after Start = %+v, want the baseline", got)
		}

		select {
		case c := <-sub:
			if c.Snapshot.CPUCount != 2 {
				t.Errorf("CPUCount = %d, want 2", c.Snapshot.CPUCount)
			}
			if len(c.Dimensions) != 1 || c.Dimensions[0] != DimCPU {
				t.Errorf("Dimensions = %v, want [cpu]", c.Dimensions)
			}
		case <-time.After(time.Minute):
			t.Fatal("drift between baseline and current limits was never reported")
		}
		if got := w.Current(); got.CPUCount != 2 {
			t.Errorf("Current after the commit = %+v, want 2 CPUs", got)
		}
	})
}

func TestWatcher_NoChangeNoEmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg, proc := newTestRoots(t)
		writeCgroupV2(t, cg, 200000, 100000, 1<<30)
		writeProc(t, proc, 8, 16<<30)

		w := newBubbleWatcher(20*time.Millisecond, 20*time.Millisecond)
		w.SetPollInterval(10 * time.Millisecond)
		sub, _ := w.Subscribe()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.Start(ctx, primed(w))

		select {
		case c := <-sub:
			t.Fatalf("unexpected commit: %+v", c)
		case <-time.After(150 * time.Millisecond):
			// no change → no emit, as expected
		}
	})
}

func TestWatcher_ScaleUpCommitsAfterDebounce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg, proc := newTestRoots(t)
		writeCgroupV2(t, cg, 200000, 100000, 1<<30) // 2 CPUs, 1 GiB
		writeProc(t, proc, 8, 16<<30)

		w := newBubbleWatcher(50*time.Millisecond, 1*time.Second)
		w.SetPollInterval(10 * time.Millisecond)
		sub, _ := w.Subscribe()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.Start(ctx, primed(w))

		// Bump CPU to 4 cores.
		writeCgroupV2(t, cg, 400000, 100000, 1<<30)

		select {
		case c := <-sub:
			if c.Snapshot.CPUCount != 4 {
				t.Errorf("CPUCount = %d, want 4", c.Snapshot.CPUCount)
			}
			if len(c.Dimensions) != 1 || c.Dimensions[0] != DimCPU {
				t.Errorf("Dimensions = %v, want [cpu]", c.Dimensions)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("no commit observed")
		}
	})
}

func TestWatcher_ScaleDownUsesLongerDebounce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg, proc := newTestRoots(t)
		writeCgroupV2(t, cg, 400000, 100000, 1<<30) // 4 CPUs
		writeProc(t, proc, 8, 16<<30)

		w := newBubbleWatcher(10*time.Millisecond, 200*time.Millisecond)
		w.SetPollInterval(10 * time.Millisecond)
		sub, _ := w.Subscribe()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.Start(ctx, primed(w))

		// Drop to 2 CPUs.
		writeCgroupV2(t, cg, 200000, 100000, 1<<30)

		// Should NOT have committed within scale-up window (10 ms).
		select {
		case c := <-sub:
			t.Fatalf("scale-down committed too eagerly: %+v", c)
		case <-time.After(80 * time.Millisecond):
		}
		// Should commit by the scale-down window (200 ms + slack).
		select {
		case c := <-sub:
			if c.Snapshot.CPUCount != 2 {
				t.Errorf("CPUCount = %d, want 2", c.Snapshot.CPUCount)
			}
		case <-time.After(400 * time.Millisecond):
			t.Fatal("scale-down never committed")
		}
	})
}

func TestWatcher_TransientFlipDoesNotEmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg, proc := newTestRoots(t)
		writeCgroupV2(t, cg, 200000, 100000, 1<<30)
		writeProc(t, proc, 8, 16<<30)

		w := newBubbleWatcher(100*time.Millisecond, 100*time.Millisecond)
		w.SetPollInterval(10 * time.Millisecond)
		sub, _ := w.Subscribe()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.Start(ctx, primed(w))

		// Bump to 4, then revert to 2 within the debounce window.
		writeCgroupV2(t, cg, 400000, 100000, 1<<30)
		time.Sleep(40 * time.Millisecond)
		writeCgroupV2(t, cg, 200000, 100000, 1<<30)

		select {
		case c := <-sub:
			t.Fatalf("transient flip should not commit: %+v", c)
		case <-time.After(200 * time.Millisecond):
		}
	})
}

func TestWatcher_SubIntegerWobbleDoesNotEmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg, proc := newTestRoots(t)
		// 1.2 CPUs: floor is 1.
		writeCgroupV2(t, cg, 120000, 100000, 1<<30)
		writeProc(t, proc, 8, 16<<30)

		w := newBubbleWatcher(30*time.Millisecond, 30*time.Millisecond)
		w.SetPollInterval(10 * time.Millisecond)
		sub, _ := w.Subscribe()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.Start(ctx, primed(w))

		// Move quota to 1.4 (floor still 1).
		writeCgroupV2(t, cg, 140000, 100000, 1<<30)

		select {
		case c := <-sub:
			t.Fatalf("sub-integer quota wobble should not commit: %+v", c)
		case <-time.After(150 * time.Millisecond):
		}
	})
}

func TestWatcher_MemoryChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg, proc := newTestRoots(t)
		writeCgroupV2(t, cg, 200000, 100000, 1<<30) // 1 GiB
		writeProc(t, proc, 8, 16<<30)

		w := newBubbleWatcher(30*time.Millisecond, 200*time.Millisecond)
		w.SetPollInterval(10 * time.Millisecond)
		sub, _ := w.Subscribe()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.Start(ctx, primed(w))

		// Bump memory to 2 GiB; CPU unchanged.
		writeCgroupV2(t, cg, 200000, 100000, 2<<30)

		select {
		case c := <-sub:
			if c.Snapshot.MemoryBytes != 2<<30 {
				t.Errorf("MemoryBytes = %d, want 2 GiB", c.Snapshot.MemoryBytes)
			}
			if len(c.Dimensions) != 1 || c.Dimensions[0] != DimMemory {
				t.Errorf("Dimensions = %v, want [memory]", c.Dimensions)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("memory change never committed")
		}
	})
}

func TestWatcher_CurrentSeedsAtStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg, proc := newTestRoots(t)
		writeCgroupV2(t, cg, 300000, 100000, 1<<30)
		writeProc(t, proc, 8, 16<<30)

		w := newBubbleWatcher(10*time.Millisecond, 10*time.Millisecond)
		w.SetPollInterval(10 * time.Millisecond)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.Start(ctx, primed(w))

		// Allow the goroutine a tick to settle but we don't actually
		// need it: Start primes Current synchronously.
		got := w.Current()
		if got.CPUCount != 3 {
			t.Errorf("Current.CPUCount = %d, want 3", got.CPUCount)
		}
	})
}

func TestWatcher_StopCancelsLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg, proc := newTestRoots(t)
		writeCgroupV2(t, cg, 200000, 100000, 1<<30)
		writeProc(t, proc, 8, 16<<30)

		w := newBubbleWatcher(10*time.Millisecond, 10*time.Millisecond)
		w.SetPollInterval(10 * time.Millisecond)

		ctx, cancel := context.WithCancel(context.Background())
		w.Start(ctx, primed(w))
		cancel()
		// synctest.Wait drains the bubble: it returns once the loop
		// goroutine has observed the cancel and exited, so a regression
		// that leaks the goroutine would deadlock the bubble here.
		synctest.Wait()
	})
}

package supervisor

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/reaper"
)

// syncLogBuffer is a goroutine-safe sink for the orchestrator's log in
// tests that assert on what was (not) logged.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// bootShutdownFixture boots "a" (probe never passes, long timeout) and
// "b", cancels the supervisor ctx while a's probe is still polling, and
// returns Run's exit code plus everything it logged.
func bootShutdownFixture(t *testing.T, onTimeout config.ReadyOnTimeout) (code int, logged string, f *orchTestFixture, captured *capturedProcs) {
	t.Helper()
	svcs := []config.Service{dummyService("a", true), dummyService("b", false)}
	svcs[0].Ready.Timeout = config.Duration(30 * time.Second)
	svcs[0].Ready.Interval = config.Duration(10 * time.Millisecond)
	svcs[0].Ready.OnTimeout = onTimeout

	f, captured = newCapturingFixture(t, svcs, "")
	f.probeErr["a"] = errors.New("never ready")
	var logBuf syncLogBuffer
	f.orch.log = slog.New(slog.NewTextHandler(&logBuf, nil))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.start(ctx)

	a := f.nextProcess(2 * time.Second)
	// Let the probe loop get going so the cancel lands inside it.
	time.Sleep(50 * time.Millisecond)
	cancel()
	go a.pushExit(reaper.ExitInfo{Signaled: true, Signal: 15})

	code = f.awaitExit(3 * time.Second)
	return code, logBuf.String(), f, captured
}

// A stop request during initial boot is a shutdown: same exit code as
// one that arrives after boot, no "boot failed", and the services that
// had not started yet stay unstarted.
func TestRun_ShutdownDuringBootIsNotABootFailure(t *testing.T) {
	code, logged, _, captured := bootShutdownFixture(t, config.ReadyFail)

	if code != 0 {
		t.Errorf("exit code = %d, want 0 (normal shutdown)\nlog:\n%s", code, logged)
	}
	if strings.Contains(logged, "boot failed") {
		t.Errorf("shutdown during boot logged as a boot failure:\n%s", logged)
	}
	if !strings.Contains(logged, "shutdown requested during boot") {
		t.Errorf("missing the shutdown-during-boot log line:\n%s", logged)
	}
	if got := len(captured.snapshot()); got != 1 {
		t.Errorf("%d services spawned, want 1: b must not start once shutdown began", got)
	}
}

// on_timeout = "continue" tolerates a probe that runs out its timeout.
// It must not turn a probe canceled by shutdown into "ready".
func TestRun_ShutdownDuringBootDoesNotMarkReady(t *testing.T) {
	code, logged, f, captured := bootShutdownFixture(t, config.ReadyContinue)

	if code != 0 {
		t.Errorf("exit code = %d, want 0 (normal shutdown)\nlog:\n%s", code, logged)
	}
	if strings.Contains(logged, "continuing per on_timeout") {
		t.Errorf("canceled probe was treated as a tolerated timeout:\n%s", logged)
	}
	for _, r := range f.orch.snapshotRunners() {
		if r.Cfg().Name == "a" && r.Snapshot().ReadyPassed {
			t.Errorf("service a marked ready although its probe was canceled by shutdown")
		}
	}
	if got := len(captured.snapshot()); got != 1 {
		t.Errorf("%d services spawned, want 1: b must not start once shutdown began", got)
	}
}

// An expired boot_timeout is still a boot failure: only a canceled
// supervisor ctx counts as a stop request.
func TestRun_BootTimeoutIsStillABootFailure(t *testing.T) {
	svcs := []config.Service{dummyService("a", true)}
	svcs[0].Ready.Timeout = config.Duration(30 * time.Second)
	svcs[0].Ready.Interval = config.Duration(10 * time.Millisecond)

	f, _ := newCapturingFixture(t, svcs, "")
	f.cfg.Globals.BootTimeout = config.Duration(100 * time.Millisecond)
	f.probeErr["a"] = errors.New("never ready")

	f.start(context.Background())
	a := f.nextProcess(2 * time.Second)
	go a.pushExit(reaper.ExitInfo{Signaled: true, Signal: 15})

	if code := f.awaitExit(3 * time.Second); code != 1 {
		t.Errorf("exit code = %d, want 1 (boot_timeout exceeded)", code)
	}
}

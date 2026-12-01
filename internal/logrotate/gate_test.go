package logrotate

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A pass runs only inside the gate: skipped while the gate is shut,
// and released again after every pass that ran.
func TestRunGated(t *testing.T) {
	var (
		mu       sync.Mutex
		open     bool
		held     int
		passes   atomic.Int32
		unpaired atomic.Bool
	)
	hold := func() (func(), bool) {
		mu.Lock()
		defer mu.Unlock()
		if !open {
			return nil, false
		}
		held++
		return func() {
			mu.Lock()
			held--
			mu.Unlock()
		}, true
	}
	targets := func() []Target {
		mu.Lock()
		if held != 1 {
			unpaired.Store(true)
		}
		mu.Unlock()
		passes.Add(1)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunGated(ctx, 2*time.Millisecond, targets, hold, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	time.Sleep(40 * time.Millisecond)
	if n := passes.Load(); n != 0 {
		t.Errorf("%d pass(es) ran while the gate was shut", n)
	}
	mu.Lock()
	open = true
	mu.Unlock()
	for deadline := time.Now().Add(2 * time.Second); passes.Load() < 3 && time.Now().Before(deadline); {
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	<-done

	if passes.Load() < 3 {
		t.Fatalf("%d pass(es) ran with the gate open, want several", passes.Load())
	}
	if unpaired.Load() {
		t.Error("a pass ran outside the gate")
	}
	mu.Lock()
	defer mu.Unlock()
	if held != 0 {
		t.Errorf("gate still held %d time(s) after Run returned", held)
	}
}

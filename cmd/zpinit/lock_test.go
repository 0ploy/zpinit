package main

import (
	"errors"
	"path/filepath"
	"testing"
)

// flock conflicts between two open file descriptions even inside one
// process, so a second lockInstance stands in for a second zpinit.
func TestLockInstance(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "zpinit.sock")
	if err := lockInstance(socket); err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if err := lockInstance(socket); !errors.Is(err, errAlreadyRunning) {
		t.Fatalf("second lock: err = %v, want errAlreadyRunning", err)
	}
	// A different control socket is a different instance.
	if err := lockInstance(filepath.Join(t.TempDir(), "other.sock")); err != nil {
		t.Fatalf("lock on another socket: %v", err)
	}
}

// A missing directory is reported as a plain error, never as
// "already running": the caller keeps booting on it.
func TestLockInstance_Unavailable(t *testing.T) {
	err := lockInstance(filepath.Join(t.TempDir(), "missing", "zpinit.sock"))
	if err == nil || errors.Is(err, errAlreadyRunning) {
		t.Fatalf("err = %v, want a non-running error", err)
	}
}

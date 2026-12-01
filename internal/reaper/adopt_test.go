package reaper

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// A child started behind the reaper's back (which is what an inherited
// child is, to the image that inherits it) is reaped and reported once
// adopted. The case that matters most is the child that is already
// dead: it must still be a zombie when the first Reap runs, and its
// status must reach the adopter instead of the orphan log.
func TestAdopt_ReportsTheExitOfAnInheritedChild(t *testing.T) {
	r := New(discardLogger())

	cmd := exec.Command("/bin/sh", "-c", "exit 7")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	// Give it time to die: nothing reaps yet, so it stays a zombie.
	time.Sleep(100 * time.Millisecond)

	ch := r.Adopt(pid)
	if got := r.Tracked(); len(got) != 1 || got[0] != pid {
		t.Fatalf("Tracked() = %v, want [%d]", got, pid)
	}
	select {
	case info := <-ch:
		t.Fatalf("exit %+v reported before any Reap", info)
	default:
	}

	defer drainReaper(t, r)()
	select {
	case info := <-ch:
		if info.PID != pid || info.ExitCode != 7 || info.Signaled {
			t.Errorf("exit = %+v, want pid %d code 7", info, pid)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the adopted child's exit never arrived")
	}
	if got := r.Tracked(); len(got) != 0 {
		t.Errorf("Tracked() = %v after the reap, want none", got)
	}
}

func TestAdopt_LiveChild(t *testing.T) {
	r := New(discardLogger())
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ch := r.Adopt(cmd.Process.Pid)
	defer drainReaper(t, r)()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case info := <-ch:
		if !info.Signaled || info.Signal != syscall.SIGTERM {
			t.Errorf("exit = %+v, want killed by SIGTERM", info)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("exit never arrived")
	}
}

// A PID that is not this process's child is never adopted: signalling
// it later would hit a stranger.
func TestAdopt_RefusesWhatIsNotAChild(t *testing.T) {
	r := New(discardLogger())
	pids := []int{0, -5}
	if os.Getpid() != 1 {
		// Exists, is not ours. (Off Linux the dev build cannot tell and
		// takes any existing process; see isOwnChild.)
		if runtime.GOOS == "linux" {
			pids = append(pids, 1, os.Getppid())
		}
	}
	for _, pid := range pids {
		select {
		case info := <-r.Adopt(pid):
			if info.PID != pid || info.ExitCode != 255 {
				t.Errorf("Adopt(%d) reported %+v, want exit 255", pid, info)
			}
		default:
			t.Errorf("Adopt(%d) registered a process that is not a child", pid)
		}
	}
	if got := r.Tracked(); len(got) != 0 {
		t.Errorf("Tracked() = %v, want none", got)
	}
}

func TestSetPaused_RefusesSpawns(t *testing.T) {
	r := New(discardLogger())
	defer drainReaper(t, r)()
	spawned := false
	spawn := func() (*os.Process, error) {
		spawned = true
		cmd := exec.Command("/bin/sh", "-c", ":")
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return cmd.Process, nil
	}

	r.SetPaused(true)
	if _, _, err := r.SpawnTracked(spawn); !errors.Is(err, ErrPaused) || spawned {
		t.Fatalf("SpawnTracked while paused: err %v, spawned %v", err, spawned)
	}
	r.SetPaused(false)
	_, ch, err := r.SpawnTracked(spawn)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("child spawned after the pause was never reaped")
	}
}

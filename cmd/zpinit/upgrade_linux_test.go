//go:build linux

package main

import (
	"os"
	"os/exec"
	"slices"
	"syscall"
	"testing"

	"github.com/0ploy/zpinit/internal/handover"
)

func fdCloexec(t *testing.T, fd int) bool {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	return flags&syscall.FD_CLOEXEC != 0
}

func silent(string, ...any) {}

// The handover variables must never outlive the first lines of main,
// whatever they say: a child that inherited them would take itself for
// the incoming image of an upgrade.
func TestTakeoverFromEnv(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		os.Unsetenv(handover.EnvFDs)
		if _, _, ok := takeoverFromEnv(silent); ok {
			t.Error("a plain start was taken for a takeover")
		}
	})

	t.Run("a real handover", func(t *testing.T) {
		f, err := handover.NewBlob([]byte("{}"), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fd := int(f.Fd())
		if err := handover.SetCloexec(fd, false); err != nil {
			t.Fatal(err)
		}
		want := handover.NoFDs()
		want.State = fd
		t.Setenv(handover.EnvFDs, want.Env())
		t.Setenv(handover.EnvRollback, "the reason")

		fds, rolledBack, ok := takeoverFromEnv(silent)
		if !ok || fds.State != fd || rolledBack != "the reason" {
			t.Fatalf("takeoverFromEnv = %+v, %q, %v", fds, rolledBack, ok)
		}
		if !fdCloexec(t, fd) {
			t.Error("the state descriptor is still inheritable")
		}
		for _, name := range []string{handover.EnvFDs, handover.EnvRollback} {
			if _, set := os.LookupEnv(name); set {
				t.Errorf("%s is still in the environment", name)
			}
		}
	})

	// Set by hand on a fresh start (`docker run -e ...`): there is no
	// such descriptor, so this is a boot.
	for name, value := range map[string]string{
		"no such descriptor": "state=987654",
		"malformed":          "state=banana",
		"a standard stream":  "state=1",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(handover.EnvFDs, value)
			if _, _, ok := takeoverFromEnv(silent); ok {
				t.Errorf("%q was taken for a takeover", value)
			}
			if _, set := os.LookupEnv(handover.EnvFDs); set {
				t.Error("the variable is still in the environment")
			}
		})
	}
}

// A descriptor that merely happens to be open at that number is not a
// handover: a state is always a regular file.
func TestTakeoverFromEnv_NotAFile(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	t.Setenv(handover.EnvFDs, handover.FDs{State: int(r.Fd()), Rollback: -1, Lock: -1, Reply: -1, Listener: -1}.Env())
	if _, _, ok := takeoverFromEnv(silent); ok {
		t.Error("a pipe was taken for an upgrade state")
	}
}

func TestChildPIDs(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if !slices.Contains(childPIDs(), pid) {
		t.Errorf("childPIDs() = %v, want it to list %d", childPIDs(), pid)
	}
	_ = cmd.Process.Kill()
	// Dead but not reaped: a zombie is not something left to stop.
	for i := 0; i < 200 && slices.Contains(childPIDs(), pid); i++ {
		syscall.Nanosleep(&syscall.Timespec{Nsec: 5e6}, nil)
	}
	if slices.Contains(childPIDs(), pid) {
		t.Errorf("childPIDs() still lists the zombie %d", pid)
	}
	_ = cmd.Wait()
}

func TestAdoptInstanceLock(t *testing.T) {
	old := instanceLockFD
	defer func() { instanceLockFD = old }()

	adoptInstanceLock(-1)
	if instanceLockFD != old {
		t.Error("an absent lock replaced the one held")
	}
	f, err := handover.NewBlob([]byte("x"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd := int(f.Fd())
	_ = handover.SetCloexec(fd, false)
	adoptInstanceLock(fd)
	if instanceLockFD != fd || !fdCloexec(t, fd) {
		t.Errorf("lock fd = %d (close-on-exec %v), want %d adopted and not inheritable", instanceLockFD, fdCloexec(t, fd), fd)
	}
}

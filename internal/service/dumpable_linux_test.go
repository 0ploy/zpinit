//go:build linux

package service

import (
	"os/exec"
	"syscall"
	"testing"
)

func setDumpable(t *testing.T, v uintptr) {
	t.Helper()
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_DUMPABLE, v, 0); errno != 0 {
		t.Fatalf("prctl(PR_SET_DUMPABLE, %d): %v", v, errno)
	}
}

// A credential switch in a child clears the flag on zpinit. The switch
// itself needs root, so the test clears the flag directly and checks
// what Start does about it.
func TestStartRestoresDumpable(t *testing.T) {
	if !dumpableAtStart {
		t.Skip("test binary did not start dumpable")
	}
	t.Cleanup(func() { setDumpable(t, 1) })

	// With a Credential: restored, whether the start worked or not.
	for _, path := range []string{"/bin/true", "/nonexistent/zpinit-test"} {
		setDumpable(t, 0)
		cmd := exec.Command(path)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
			Uid: uint32(syscall.Getuid()), Gid: uint32(syscall.Getgid()), NoSetGroups: true,
		}}
		if err := Start(cmd); err == nil {
			_ = cmd.Wait()
		}
		if !isDumpable() {
			t.Errorf("Start(%s) with a Credential left zpinit non-dumpable", path)
		}
	}

	// Without one nothing in the child touches the flag, so Start must
	// not either: a process that is non-dumpable for another reason
	// stays that way.
	setDumpable(t, 0)
	cmd := exec.Command("/bin/true")
	if err := Start(cmd); err != nil {
		t.Fatalf("start: %v", err)
	}
	_ = cmd.Wait()
	if isDumpable() {
		t.Error("Start without a Credential made zpinit dumpable")
	}
}

// A zpinit the kernel started non-dumpable is not made dumpable.
func TestRestoreDumpableRespectsStartState(t *testing.T) {
	if !dumpableAtStart {
		t.Skip("test binary did not start dumpable")
	}
	t.Cleanup(func() {
		dumpableAtStart = true
		setDumpable(t, 1)
	})
	dumpableAtStart = false
	setDumpable(t, 0)
	restoreDumpable()
	if isDumpable() {
		t.Error("restoreDumpable overrode a non-dumpable start state")
	}
}

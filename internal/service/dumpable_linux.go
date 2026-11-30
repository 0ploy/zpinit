//go:build linux

package service

import "syscall"

// dumpableAtStart is whether zpinit was dumpable when it started. That
// is the normal state. It is not when the kernel decided otherwise at
// exec (a binary root cannot read, fs.suid_dumpable), and then
// restoreDumpable leaves it alone.
var dumpableAtStart = isDumpable()

func isDumpable() bool {
	r, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_GET_DUMPABLE, 0, 0)
	return errno == 0 && r == 1
}

// restoreDumpable undoes a side effect of starting a child under another
// identity. Go starts children with CLONE_VFORK|CLONE_VM, so until its
// exec the child runs in zpinit's address space, and it switches uid/gid
// in that window. The kernel answers a credential change by marking the
// address space non-dumpable; the child gets a fresh one at exec, zpinit
// keeps the mark for good.
//
// A non-dumpable PID 1 has /proc/1/environ, /proc/1/exe and friends
// readable only with CAP_SYS_PTRACE, which root in a container does not
// have by default. Tools that look there to find out what they run in
// (facter, systemd-detect-virt) then fail or warn, and only from the
// first service with a `user` on, so the same image behaves differently
// depending on its services.
//
// The flag is per address space, not per thread, so this can run on any
// thread. It must not run while ANOTHER child is between its uid switch
// and its exec, though: that child has the new identity and still
// shares zpinit's memory, and the cleared flag is the only thing that
// keeps a process of the same uid from attaching to it (ptrace,
// /proc/<pid>/mem) and writing into PID 1. Start serializes the spawn
// and the restore for that reason; don't call this from anywhere else.
func restoreDumpable() {
	if !dumpableAtStart {
		return
	}
	_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_DUMPABLE, 1, 0)
}

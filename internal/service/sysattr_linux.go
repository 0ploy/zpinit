//go:build linux

package service

import "syscall"

// baseSysProcAttr returns a SysProcAttr configured for our spawn model:
//   - Setpgid puts the child in its own process group, so PGID kill reaches
//     forks and double-forks (php-fpm master + workers, etc.).
//   - Pdeathsig SIGKILLs the child if zpinit itself dies; belt-and-braces
//     for the case where the supervisor crashes before reaping.
//
// Pdeathsig caveat: the kernel fires PR_SET_PDEATHSIG when the spawning
// THREAD dies, not the process. That is safe today only because nothing
// in zpinit calls runtime.LockOSThread (a locked goroutine's exit kills
// its thread, which would SIGKILL every child spawned from it). If a
// future change needs LockOSThread, spawning must move off that thread.
//
// The same caveat is why a zpinit that is PID 1 sets none (see
// armPdeathsig): an in-place upgrade execs a new zpinit over this one,
// execve ends every thread but the calling one, and each child spawned
// from one of the others would be SIGKILLed although zpinit lives on.
//
// pdeathsig false (a service's `pdeathsig = false`, or zpinit being
// PID 1) leaves the child without it, so it outlives a zpinit restart.
func baseSysProcAttr(pdeathsig bool) *syscall.SysProcAttr {
	a := &syscall.SysProcAttr{Setpgid: true}
	if pdeathsig {
		a.Pdeathsig = syscall.SIGKILL
	}
	return a
}

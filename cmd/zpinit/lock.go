package main

import (
	"errors"
	"fmt"
	"syscall"
)

var errAlreadyRunning = errors.New("another zpinit is already supervising")

func lockPath(socket string) string { return socket + ".lock" }

// lockInstance takes an exclusive flock on <socket>.lock and keeps it
// for the life of the process. errAlreadyRunning means another
// supervisor holds it; any other error means the lock could not be
// attempted at all.
//
// The descriptor is deliberately a raw fd that is never closed: an
// *os.File would be closed by its finalizer once unreferenced, which
// silently drops the lock. O_CLOEXEC keeps it out of every child, so
// only this process holds the lock and the kernel releases it when
// the process dies (SIGKILL included): a leftover lock file is inert.
func lockInstance(socket string) error {
	path := lockPath(socket)
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errAlreadyRunning
		}
		return fmt.Errorf("flock %s: %w", path, err)
	}
	return nil
}

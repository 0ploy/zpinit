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
	instanceLockFD = fd
	return nil
}

// instanceLockFD is the descriptor holding the instance lock, or -1
// when this process holds none. An in-place upgrade passes it to the
// next image through execve (a flock belongs to the open file, so it
// stays held across the exec): releasing and re-taking it would leave a
// gap in which a second zpinit could win the lock and start everything
// twice.
var instanceLockFD = -1

// adoptInstanceLock takes over a lock descriptor inherited from the
// previous image.
func adoptInstanceLock(fd int) {
	if fd < 0 {
		return
	}
	syscall.CloseOnExec(fd)
	instanceLockFD = fd
}

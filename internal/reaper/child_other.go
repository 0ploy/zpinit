//go:build !linux

package reaper

import (
	"errors"
	"syscall"
)

// isOwnChild has no /proc to ask off Linux; the dev build settles for
// "the process exists".
func isOwnChild(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

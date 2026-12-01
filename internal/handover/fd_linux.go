//go:build linux

package handover

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// maxStateSize bounds what ReadFD accepts. A State is a few kilobytes
// plus the environment; anything near this is not a State.
const maxStateSize = 64 << 20

// NewBlob returns an open, anonymous, close-on-exec file holding data:
// a memfd where the kernel has one, otherwise an already-unlinked
// temporary file in the first of dirs that takes one. Either way no
// name is left behind and the bytes are gone with the last descriptor.
// That matters because a State carries the environment, secrets
// included.
func NewBlob(data []byte, dirs ...string) (*os.File, error) {
	f, err := memfd("zpinit-upgrade")
	if err != nil {
		f, err = unlinkedTemp(dirs)
		if err != nil {
			return nil, err
		}
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		f.Close()
		return nil, fmt.Errorf("write upgrade state: %w", err)
	}
	return f, nil
}

func memfd(name string) (*os.File, error) {
	if sysMemfdCreate == 0 {
		return nil, errors.ErrUnsupported
	}
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return nil, err
	}
	const mfdCloexec = 1
	fd, _, errno := syscall.Syscall(sysMemfdCreate, uintptr(unsafe.Pointer(p)), mfdCloexec, 0)
	if errno != 0 {
		return nil, errno
	}
	return os.NewFile(fd, name), nil
}

func unlinkedTemp(dirs []string) (*os.File, error) {
	dirs = append(append([]string(nil), dirs...), os.TempDir())
	var firstErr error
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		f, err := os.CreateTemp(dir, ".zpinit-upgrade-*")
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := os.Remove(f.Name()); err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	}
	return nil, fmt.Errorf("no place for the upgrade state: %w", firstErr)
}

// ReadFD reads the whole file behind fd from offset 0, without moving
// its offset and without taking ownership of the descriptor: a rollback
// hands the same descriptor to the previous image, which reads it
// again.
func ReadFD(fd int) ([]byte, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("upgrade state fd %d: %w", fd, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return nil, fmt.Errorf("upgrade state fd %d is not a regular file", fd)
	}
	if st.Size <= 0 || st.Size > maxStateSize {
		return nil, fmt.Errorf("upgrade state fd %d has implausible size %d", fd, st.Size)
	}
	buf := make([]byte, st.Size)
	for off := 0; off < len(buf); {
		n, err := syscall.Pread(fd, buf[off:], int64(off))
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read upgrade state: %w", err)
		}
		if n == 0 {
			return nil, errors.New("read upgrade state: short file")
		}
		off += n
	}
	return buf, nil
}

// SetCloexec sets or clears close-on-exec on fd. The handover
// descriptors are close-on-exec at every moment except across the one
// execve they are meant to survive: left inheritable, they would leak
// into every service zpinit starts afterwards.
func SetCloexec(fd int, on bool) error {
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 {
		return errno
	}
	if on {
		flags |= syscall.FD_CLOEXEC
	} else {
		flags &^= syscall.FD_CLOEXEC
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFD, flags); errno != 0 {
		return errno
	}
	return nil
}

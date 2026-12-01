//go:build !linux

package handover

import (
	"errors"
	"os"
)

// The in-place upgrade is Linux-only; these exist so the dev build
// compiles.

func NewBlob(data []byte, dirs ...string) (*os.File, error) { return nil, errors.ErrUnsupported }

func ReadFD(fd int) ([]byte, error) { return nil, errors.ErrUnsupported }

func SetCloexec(fd int, on bool) error { return errors.ErrUnsupported }

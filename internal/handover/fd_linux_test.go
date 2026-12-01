//go:build linux

package handover

import (
	"bytes"
	"os"
	"syscall"
	"testing"
)

func cloexec(t *testing.T, fd int) bool {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	return flags&syscall.FD_CLOEXEC != 0
}

func TestBlobAndCloexec(t *testing.T) {
	data := bytes.Repeat([]byte("state "), 5000)
	f, err := NewBlob(data, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd := int(f.Fd())

	// Born close-on-exec: it holds the environment.
	if !cloexec(t, fd) {
		t.Error("a new blob is inheritable")
	}
	// Read twice: a rollback hands the same descriptor to the previous
	// image, which reads it again from the start.
	for i := 0; i < 2; i++ {
		got, err := ReadFD(fd)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("read %d: %d bytes, %v; want the %d written", i, len(got), err, len(data))
		}
	}

	if err := SetCloexec(fd, false); err != nil || cloexec(t, fd) {
		t.Errorf("SetCloexec(false): %v, still close-on-exec: %v", err, cloexec(t, fd))
	}
	if err := SetCloexec(fd, true); err != nil || !cloexec(t, fd) {
		t.Errorf("SetCloexec(true): %v", err)
	}
}

// Without memfd the blob is an unlinked file: nothing with a name is
// left behind.
func TestUnlinkedTempLeavesNoFile(t *testing.T) {
	dir := t.TempDir()
	f, err := unlinkedTemp([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("%d file(s) left in %s", len(entries), dir)
	}
	if _, err := f.WriteAt([]byte("x"), 0); err != nil {
		t.Errorf("the unlinked file is not writable: %v", err)
	}
}

func TestReadFDRefusesWhatIsNotAState(t *testing.T) {
	if _, err := ReadFD(987654); err == nil {
		t.Error("read a descriptor that is not open")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err := ReadFD(int(r.Fd())); err == nil {
		t.Error("read a pipe as a state")
	}
	empty, err := NewBlob(nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	if _, err := ReadFD(int(empty.Fd())); err == nil {
		t.Error("read an empty file as a state")
	}
}

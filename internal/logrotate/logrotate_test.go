package logrotate

import (
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestBelowLimitIsUntouched(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	if err := os.WriteFile(p, []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	rotated, err := New().Check(Target{Path: p, MaxSize: 5, Backups: 3})
	if rotated || err != nil {
		t.Fatalf("rotated=%v err=%v, want false/nil", rotated, err)
	}
	if got := read(t, p); got != "12345" {
		t.Fatalf("content changed: %q", got)
	}
}

func TestMissingFileAndDisabled(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nope.log")
	if rotated, err := New().Check(Target{Path: p, MaxSize: 1, Backups: 1}); rotated || err != nil {
		t.Fatalf("missing file: rotated=%v err=%v", rotated, err)
	}
	if err := os.WriteFile(p, []byte("lots of data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rotated, err := New().Check(Target{Path: p, MaxSize: 0, Backups: 1}); rotated || err != nil {
		t.Fatalf("max_size 0: rotated=%v err=%v", rotated, err)
	}
}

// The property the whole design rests on: the writer's descriptor
// stays valid across a rotation (same inode) and, being O_APPEND,
// continues at the start of the truncated file.
func TestWriterKeepsInodeAndAppendsAfterRotation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "svc.log")
	w, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.WriteString("first generation\n"); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(p)

	rotated, err := New().Check(Target{Path: p, MaxSize: 4, Backups: 2})
	if !rotated || err != nil {
		t.Fatalf("rotated=%v err=%v", rotated, err)
	}
	if _, err := w.WriteString("second\n"); err != nil {
		t.Fatal(err)
	}

	after, _ := os.Stat(p)
	if !os.SameFile(before, after) {
		t.Fatal("rotation replaced the inode; an inherited descriptor would now write to a dead file")
	}
	if got := read(t, p); got != "second\n" {
		t.Fatalf("live file = %q, want only the post-rotation write (no sparse hole)", got)
	}
	if got := read(t, p+".1"); got != "first generation\n" {
		t.Fatalf("backup = %q", got)
	}
	if st, _ := os.Stat(p + ".1"); st.Mode().Perm() != 0o640 {
		t.Fatalf("backup mode = %v, want the source's 0640", st.Mode().Perm())
	}
}

func TestBackupsShiftAndOldestIsDropped(t *testing.T) {
	p := filepath.Join(t.TempDir(), "svc.log")
	for _, gen := range []string{"one", "two", "three", "four"} {
		if err := os.WriteFile(p, []byte(gen), 0o644); err != nil {
			t.Fatal(err)
		}
		if rotated, err := New().Check(Target{Path: p, MaxSize: 1, Backups: 2}); !rotated || err != nil {
			t.Fatalf("%s: rotated=%v err=%v", gen, rotated, err)
		}
	}
	if got := read(t, p+".1"); got != "four" {
		t.Fatalf(".1 = %q", got)
	}
	if got := read(t, p+".2"); got != "three" {
		t.Fatalf(".2 = %q", got)
	}
	if _, err := os.Stat(p + ".3"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf(".3 should not exist, stat err = %v", err)
	}
}

func TestZeroBackupsTruncatesOnly(t *testing.T) {
	p := filepath.Join(t.TempDir(), "svc.log")
	if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rotated, err := New().Check(Target{Path: p, MaxSize: 1, Backups: 0}); !rotated || err != nil {
		t.Fatalf("rotated=%v err=%v", rotated, err)
	}
	if got := read(t, p); got != "" {
		t.Fatalf("live file = %q", got)
	}
	if _, err := os.Stat(p + ".1"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no backup expected, stat err = %v", err)
	}
}

func TestSymlinkLeafIsRejected(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("do not truncate me"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "svc.log")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	rotated, err := New().Check(Target{Path: link, MaxSize: 1, Backups: 1})
	if rotated || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("rotated=%v err=%v, want false/ELOOP", rotated, err)
	}
	if got := read(t, victim); got != "do not truncate me" {
		t.Fatalf("symlink target was modified: %q", got)
	}
}

// A backup that cannot be written must not leave the log growing
// without bound: the file is truncated and the failure reported.
func TestFailedBackupStillTruncates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "svc.log")
	if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory at .2 makes the .1 -> .2 shift fail.
	if err := os.WriteFile(p+".1", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p+".2", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	rotated, err := New().Check(Target{Path: p, MaxSize: 1, Backups: 2})
	if !rotated || err == nil || !strings.Contains(err.Error(), "backup failed") {
		t.Fatalf("rotated=%v err=%v, want true and a backup error", rotated, err)
	}
	if got := read(t, p); got != "" {
		t.Fatalf("live file = %q, want truncated", got)
	}
}

func gunzip(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCompressedBackupsShift(t *testing.T) {
	p := filepath.Join(t.TempDir(), "svc.log")
	r := New()
	for _, gen := range []string{"one", "two", "three"} {
		if err := os.WriteFile(p, []byte(gen), 0o600); err != nil {
			t.Fatal(err)
		}
		if rotated, err := r.Check(Target{Path: p, MaxSize: 1, Backups: 2, Compress: true}); !rotated || err != nil {
			t.Fatalf("%s: rotated=%v err=%v", gen, rotated, err)
		}
	}
	if got := gunzip(t, p+".1.gz"); got != "three" {
		t.Fatalf(".1.gz = %q", got)
	}
	if got := gunzip(t, p+".2.gz"); got != "two" {
		t.Fatalf(".2.gz = %q", got)
	}
	if st, _ := os.Stat(p + ".1.gz"); st.Mode().Perm() != 0o600 {
		t.Fatalf("compressed backup mode = %v, want the source's 0600", st.Mode().Perm())
	}
	for _, gone := range []string{p + ".1", p + ".2", p + ".3.gz", p + ".1.gz.tmp"} {
		if _, err := os.Stat(gone); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s should not exist, stat err = %v", gone, err)
		}
	}
}

// Turning compression on must not strand the plain copies made before.
func TestPlainBackupsAgeOutAfterCompressionIsEnabled(t *testing.T) {
	p := filepath.Join(t.TempDir(), "svc.log")
	r := New()
	rotate := func(content string, compress bool) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if rotated, err := r.Check(Target{Path: p, MaxSize: 1, Backups: 2, Compress: compress}); !rotated || err != nil {
			t.Fatalf("rotated=%v err=%v", rotated, err)
		}
	}
	rotate("plain", false)
	rotate("gz-a", true)
	if got := read(t, p+".2"); got != "plain" {
		t.Fatalf(".2 = %q", got)
	}
	rotate("gz-b", true)
	rotate("gz-c", true)
	if _, err := os.Stat(p + ".2"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("plain .2 should have aged out, stat err = %v", err)
	}
	if got := gunzip(t, p+".2.gz"); got != "gz-b" {
		t.Fatalf(".2.gz = %q", got)
	}
}

func TestMaxAge(t *testing.T) {
	p := filepath.Join(t.TempDir(), "svc.log")
	now := time.Now()
	r := New()
	r.now = func() time.Time { return now }
	target := Target{Path: p, MaxAge: time.Hour, Backups: 1}
	check := func(want bool, why string) {
		t.Helper()
		rotated, err := r.Check(target)
		if err != nil || rotated != want {
			t.Fatalf("%s: rotated=%v err=%v, want %v", why, rotated, err, want)
		}
	}
	if err := os.WriteFile(p, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	check(false, "first sight starts the clock")
	now = now.Add(59 * time.Minute)
	check(false, "younger than max_age")
	now = now.Add(time.Minute)
	check(true, "max_age reached")
	if got := read(t, p+".1"); got != "a" {
		t.Fatalf(".1 = %q", got)
	}

	now = now.Add(2 * time.Hour)
	check(false, "an empty file is never rotated")
	if err := os.WriteFile(p, []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	check(true, "old enough and non-empty")
}

// A restarted zpinit has no memory of the last rotation; the newest
// backup's mtime stands in for it.
func TestMaxAgeSurvivesRestartViaBackupMtime(t *testing.T) {
	p := filepath.Join(t.TempDir(), "svc.log")
	if err := os.WriteFile(p, []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p+".1.gz", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(p+".1.gz", old, old); err != nil {
		t.Fatal(err)
	}
	if rotated, err := New().Check(Target{Path: p, MaxAge: 2 * time.Hour, Backups: 2}); !rotated || err != nil {
		t.Fatalf("rotated=%v err=%v, want a rotation dated by the backup", rotated, err)
	}
	if rotated, err := New().Check(Target{Path: p, MaxAge: 4 * time.Hour, Backups: 2}); rotated || err != nil {
		t.Fatalf("rotated=%v err=%v, want none", rotated, err)
	}
}

// The temporary gzip file is created fresh. Whatever sits at its name
// (a leftover from a killed compression, or a hard link planted by a
// service user who can write to the log directory) is unlinked, never
// written through.
func TestCompressDoesNotWriteThroughPlantedTemp(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "svc.log")
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(victim, p+".1.gz.tmp"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rotated, err := New().Check(Target{Path: p, MaxSize: 1, Backups: 1, Compress: true}); !rotated || err != nil {
		t.Fatalf("rotated=%v err=%v", rotated, err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "keep me" {
		t.Fatalf("the hard-linked file was written through: %q", got)
	}
	if got := gunzip(t, p+".1.gz"); got != "payload" {
		t.Fatalf(".1.gz = %q", got)
	}
}

// The age trigger dates the live file by the newest backup's mtime, so
// compression has to carry it over.
func TestCompressKeepsMtime(t *testing.T) {
	p := filepath.Join(t.TempDir(), "svc.log.1")
	if err := os.WriteFile(p, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if err := compress(p); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p + ".gz")
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(old) {
		t.Fatalf("mtime = %v, want %v", st.ModTime(), old)
	}
}

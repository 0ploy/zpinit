// Package logrotate bounds the size and age of the log files services
// write.
//
// A service's log file is opened once at spawn and the descriptor is
// inherited by the child, so zpinit is never in the write path and
// cannot hand the child a fresh file. Rotation is therefore
// copy-then-truncate, the same thing logrotate's `copytruncate` does:
// the file keeps its inode, the child keeps writing through the
// descriptor it already holds, and because that descriptor is
// O_APPEND its next write lands at the new end of file. The price is
// a short window: bytes written between the end of the copy and the
// truncate are lost.
package logrotate

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strconv"
	"syscall"
	"time"
)

// Target is one log file and its limits. A file is rotated when
// either trigger fires; an empty file is never rotated.
type Target struct {
	Path string
	// MaxSize is the size in bytes above which the file is rotated.
	// 0 disables the size trigger.
	MaxSize uint64
	// MaxAge is the time since the last rotation after which the file
	// is rotated whatever its size. 0 disables the age trigger.
	MaxAge time.Duration
	// Backups is how many rotated copies (Path.1 is the newest) are
	// kept. 0 truncates without keeping a copy.
	Backups int
	// Compress gzips rotated copies (Path.1.gz).
	Compress bool
}

// Rotator checks targets against their limits. Its only state is, per
// path, when the current file's contents began, which the age trigger
// needs for a file that has no backup yet to date it by.
type Rotator struct {
	since map[string]time.Time
	now   func() time.Time
}

func New() *Rotator {
	return &Rotator{since: make(map[string]time.Time), now: time.Now}
}

// Run checks the targets every interval until ctx is cancelled.
// targets is called on every tick, so files added or removed by a
// config reload are picked up without a restart. The idle cost is one
// or two stats per file per tick; data is only copied at the moment a
// file crosses a limit.
func Run(ctx context.Context, interval time.Duration, targets func() []Target, log *slog.Logger) {
	RunGated(ctx, interval, targets, nil, log)
}

// RunGated is Run with a gate around every pass. hold is asked before
// a pass: when it says ok the pass runs and release is called after
// it, otherwise the pass is skipped and the next tick asks again. A
// nil hold means no gate.
//
// It exists for the in-place upgrade, which replaces the process image
// and must not do so between a rotation's copy and its truncate: the
// copy would be made again by the next image, into a second backup.
func RunGated(ctx context.Context, interval time.Duration, targets func() []Target, hold func() (release func(), ok bool), log *slog.Logger) {
	r := New()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if hold == nil {
			r.checkAll(targets, log)
			continue
		}
		if release, ok := hold(); ok {
			r.checkAll(targets, log)
			release()
		}
	}
}

// checkAll runs one pass. It recovers from a panic because Run lives
// in PID 1: a bug here must cost one rotation, not the container.
func (r *Rotator) checkAll(targets func() []Target, log *slog.Logger) {
	defer func() {
		if p := recover(); p != nil {
			log.Error("log rotation panic; pass skipped", "panic", p)
		}
	}()
	list := targets()
	live := make(map[string]bool, len(list))
	for _, t := range list {
		live[t.Path] = true
		rotated, err := r.Check(t)
		if err != nil {
			log.Warn("log rotation", "path", t.Path, "err", err)
		}
		if rotated {
			log.Info("log rotated", "path", t.Path, "backups", t.Backups)
		}
	}
	// Forget files no service writes any more, so the map tracks the
	// configured set rather than every path ever seen.
	for p := range r.since {
		if !live[p] {
			delete(r.since, p)
		}
	}
}

// Check rotates t.Path if it is over a limit. It reports whether the
// file was truncated. A missing file is not an error: the service may
// not have been spawned yet.
//
// A returned error together with rotated == true means the file was
// truncated but its backup is not what was asked for: the copy failed
// (typically a full disk) and there is none, or compression failed
// and the copy was left uncompressed. Truncating without a backup is
// deliberate: bounding disk use is the point of the limit, and a log
// that cannot be rotated on a full disk only makes the disk fuller.
func (r *Rotator) Check(t Target) (rotated bool, err error) {
	if t.MaxSize == 0 && t.MaxAge == 0 {
		return false, nil
	}
	// O_NOFOLLOW, like every other open of a service log path: a
	// symlink planted at the leaf must not redirect the copy or the
	// truncate to another file.
	src, err := os.OpenFile(t.Path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, fmt.Errorf("not a regular file")
	}
	now := r.now()
	if !r.due(t, st, now) {
		return false, nil
	}

	var copyErr error
	if t.Backups > 0 {
		copyErr = backup(src, st, t)
	}

	// Truncate through a fresh write handle and check it is still the
	// file that was just copied, so a path swapped mid-rotation is
	// never emptied without a backup.
	w, err := os.OpenFile(t.Path, os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, errors.Join(copyErr, err)
	}
	defer w.Close()
	wst, err := w.Stat()
	if err != nil {
		return false, errors.Join(copyErr, err)
	}
	if !os.SameFile(st, wst) {
		return false, errors.Join(copyErr, errors.New("file was replaced during rotation; not truncating"))
	}
	if err := w.Truncate(0); err != nil {
		return false, errors.Join(copyErr, err)
	}
	r.since[t.Path] = now
	if copyErr != nil {
		return true, fmt.Errorf("backup failed, truncated without one: %w", copyErr)
	}
	// Compress only now, after the truncate: gzip is slow next to a
	// kernel-side copy, and doing it first would stretch the time the
	// live file sits over its limit.
	if t.Backups > 0 && t.Compress {
		if err := compress(t.Path + ".1"); err != nil {
			return true, fmt.Errorf("compress failed, backup kept uncompressed: %w", err)
		}
	}
	return true, nil
}

// due reports whether either trigger fires for the file described by st.
func (r *Rotator) due(t Target, st fs.FileInfo, now time.Time) bool {
	if st.Size() == 0 {
		return false
	}
	if t.MaxSize > 0 && uint64(st.Size()) > t.MaxSize {
		return true
	}
	if t.MaxAge == 0 {
		return false
	}
	return now.Sub(r.contentStart(t, now)) >= t.MaxAge
}

// contentStart is when the live file's current contents began: the
// last rotation this process did, else the newest backup's mtime
// (which survives a restart of zpinit), else the first time this
// process saw the file. The last case means a file with no backup
// starts its age clock over when the container restarts.
func (r *Rotator) contentStart(t Target, now time.Time) time.Time {
	if s, ok := r.since[t.Path]; ok {
		return s
	}
	start := now
	for _, name := range []string{t.Path + ".1", t.Path + ".1.gz"} {
		if st, err := os.Lstat(name); err == nil && st.Mode().IsRegular() {
			start = st.ModTime()
			break
		}
	}
	r.since[t.Path] = start
	return start
}

// backup shifts Path.1..Path.N-1 up by one (dropping Path.N) and
// copies src to Path.1. Each generation is moved under both its plain
// and its .gz name, so toggling compression never strands old copies.
// The copy is file to file, which the Go runtime does in the kernel
// on Linux (copy_file_range), so the data does not pass through
// zpinit's memory.
func backup(src *os.File, st fs.FileInfo, t Target) error {
	name := func(i int) string { return t.Path + "." + strconv.Itoa(i) }
	for _, suffix := range []string{"", ".gz"} {
		if err := os.Remove(name(t.Backups) + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for i := t.Backups - 1; i >= 1; i-- {
			if err := os.Rename(name(i)+suffix, name(i+1)+suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	dst, err := os.OpenFile(name(1), os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, st.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// A partial backup is worse than none: it looks complete.
		_ = os.Remove(name(1))
		return err
	}
	return nil
}

// compress replaces path with path.gz, keeping mode and mtime (the
// age trigger dates the live file by the newest backup's mtime). It
// writes to a temporary name and renames, so a path.gz that exists is
// always complete. BestSpeed: this runs in PID 1 on hosts shared by
// many containers, and log text compresses well at any level.
//
// The temporary file is created with O_EXCL and its times are set
// through the open descriptor, never by name. The log directory may be
// writable by the service's user: a file or hard link planted at the
// temporary name must not be written through, and a symlink swapped in
// while gzip runs must not get its target's times changed.
func compress(path string) (err error) {
	in, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	tmp := path + ".gz.tmp"
	// A leftover from a compression cut short (container killed
	// mid-gzip) would fail the O_EXCL below on every later rotation.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, st.Mode().Perm())
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	zw, _ := gzip.NewWriterLevel(out, gzip.BestSpeed)
	_, err = io.Copy(zw, in)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		tv := syscall.NsecToTimeval(st.ModTime().UnixNano())
		err = syscall.Futimes(int(out.Fd()), []syscall.Timeval{tv, tv})
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, path+".gz"); err != nil {
		return err
	}
	return os.Remove(path)
}

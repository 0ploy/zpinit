package supervisor

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/0ploy/zpinit/internal/config"
)

// TestCmdRereadReportsSkippedFiles drives cmdReread against a config
// dir holding a mix of valid and invalid service files and asserts the
// per-file-isolation contract at the control-socket boundary: the
// response exits non-zero (so Puppet/CI notice) and names each skipped
// file with its error, while the valid file is still planned.
func TestCmdRereadReportsSkippedFiles(t *testing.T) {
	root := t.TempDir()
	sdir := filepath.Join(root, "services")
	if err := os.MkdirAll(sdir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(sdir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("10_redis.toml", `command = ["redis-server"]`)
	write("50_apache2.toml", "command = [\"apache2\"]\nreplicas = \"\"\n")

	o := &Orchestrator{log: testLog(), cfg: &config.Config{Dir: root, Globals: config.Globals{ExitCodeFrom: "default"}}}
	s := &ControlServer{orch: o, log: testLog()}

	resp := s.cmdReread()
	if resp.Code != 1 {
		t.Errorf("cmdReread Code = %d, want 1 when a file was skipped", resp.Code)
	}
	body := strings.Join(resp.Body, "\n")
	if !strings.Contains(body, "50_apache2.toml") || !strings.Contains(body, "skipped") {
		t.Errorf("response should name the skipped file:\n%s", body)
	}
	if !strings.Contains(body, "redis") {
		t.Errorf("valid service should still be planned (will start):\n%s", body)
	}
}

func TestReadLastBytes_RejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.log")
	if err := os.WriteFile(real, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.log")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	if _, err := readLastBytes(link, 4096); err == nil {
		t.Fatal("readLastBytes(symlink): want error, got nil")
	}

	if got, err := readLastBytes(real, 4096); err != nil {
		t.Fatalf("readLastBytes(real): %v", err)
	} else if got != "hello\n" {
		t.Errorf("readLastBytes(real) = %q, want %q", got, "hello\n")
	}
}

// TestComputeDiff_SkippedFileNotRemoved pins the reload-safety rule:
// a service file that failed to parse/validate (so it's absent from
// newCfg.Services but present in newCfg.SkippedFiles) must NOT be
// treated as a removal. The running service is left untouched until
// the file is fixed, rather than being torn down over a typo.
func TestComputeDiff_SkippedFileNotRemoved(t *testing.T) {
	svc := config.Service{Name: "api", Filename: "10_api.toml", Command: []string{"x"},
		Restart: config.RestartAlways, StopSignal: "TERM"}
	o := &Orchestrator{
		log: testLog(),
		cfg: &config.Config{Services: []config.Service{svc}, Globals: config.Globals{ExitCodeFrom: "default"}},
	}
	o.runners = []*Runner{NewRunner(svc, nil, 0, nil, nil, testLog())}

	// The file is now broken on disk: it parsed before but fails this
	// reload, so the loader skips it. It is gone from Services but
	// recorded in SkippedFiles.
	newCfg := &config.Config{
		Globals:      config.Globals{ExitCodeFrom: "default"},
		SkippedFiles: []config.FileError{{File: "10_api.toml", Err: errors.New("toml: bad")}},
	}
	diff := o.computeDiff(newCfg)
	if len(diff.remove) != 0 {
		t.Errorf("skipped file must not remove the running service; diff.remove = %v", diff.remove)
	}
	if len(diff.add) != 0 || len(diff.restart) != 0 {
		t.Errorf("skipped file must not add/restart; diff = %+v", diff)
	}

	// Control: with the file genuinely gone (no skip record), it IS
	// removed. Confirms the guard is the skip record, not a no-op diff.
	goneCfg := &config.Config{Globals: config.Globals{ExitCodeFrom: "default"}}
	if diff := o.computeDiff(goneCfg); len(diff.remove) != 1 {
		t.Errorf("genuinely-removed file should be removed; diff.remove = %v", diff.remove)
	}
}

func resolveTargetFixture(t *testing.T) []*Runner {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mkSvc := func(name string, replicas int) config.Service {
		return config.Service{Name: name, Filename: "10_" + name + ".toml", Replicas: config.Replicas{N: replicas}}
	}
	// Non-replicated api, three-replica consumer.
	var snap []*Runner
	snap = append(snap, expandServiceToRunners(mkSvc("api", 1), nil, nil, nil, log)...)
	snap = append(snap, expandServiceToRunners(mkSvc("consumer", 3), nil, nil, nil, log)...)
	return snap
}

func TestResolveTarget_SingleReplica(t *testing.T) {
	snap := resolveTargetFixture(t)
	rs, err := resolveTarget(snap, "api")
	if err != nil {
		t.Fatalf("api: %v", err)
	}
	if len(rs) != 1 || rs[0].DisplayName() != "api" {
		t.Errorf("got %d runners, names=%v", len(rs), runnerNames(rs))
	}
}

func TestResolveTarget_BareNameReturnsAllReplicas(t *testing.T) {
	snap := resolveTargetFixture(t)
	rs, err := resolveTarget(snap, "consumer")
	if err != nil {
		t.Fatalf("consumer: %v", err)
	}
	if len(rs) != 3 {
		t.Fatalf("got %d, want 3", len(rs))
	}
	want := []string{"consumer/0", "consumer/1", "consumer/2"}
	got := runnerNames(rs)
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestResolveTarget_SlashNSelectsOne(t *testing.T) {
	snap := resolveTargetFixture(t)
	rs, err := resolveTarget(snap, "consumer/2")
	if err != nil {
		t.Fatalf("consumer/2: %v", err)
	}
	if len(rs) != 1 || rs[0].DisplayName() != "consumer/2" {
		t.Errorf("got %v", runnerNames(rs))
	}
}

func TestResolveTarget_UnknownService(t *testing.T) {
	snap := resolveTargetFixture(t)
	if _, err := resolveTarget(snap, "ghost"); err == nil || !strings.Contains(err.Error(), "unknown service") {
		t.Errorf("expected unknown service error, got %v", err)
	}
}

func TestResolveTarget_ReplicaOutOfRange(t *testing.T) {
	snap := resolveTargetFixture(t)
	_, err := resolveTarget(snap, "consumer/9")
	if err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Errorf("expected out-of-range error, got %v", err)
	}
}

func TestResolveTarget_BadIndex(t *testing.T) {
	snap := resolveTargetFixture(t)
	_, err := resolveTarget(snap, "consumer/abc")
	if err == nil || !strings.Contains(err.Error(), "invalid replica index") {
		t.Errorf("expected parse error, got %v", err)
	}
}

func runnerNames(rs []*Runner) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.DisplayName()
	}
	return out
}

func TestReadLastBytes_RejectsNonRegular(t *testing.T) {
	dir := t.TempDir()
	if _, err := readLastBytes(dir, 4096); err == nil {
		t.Fatal("readLastBytes(directory): want error, got nil")
	} else if !strings.Contains(err.Error(), "regular") && !strings.Contains(err.Error(), "directory") {
		// Either our explicit check fired, or the OS rejected it
		// (some platforms reject directory reads earlier). Either is
		// acceptable; we just want it not to silently succeed.
		t.Logf("readLastBytes(directory) error: %v", err)
	}
}

// The control socket must be created 0600 by the bind itself (no
// window in which another UID could connect, no chmod on a path that
// could be swapped for a symlink), and the umask flip that achieves it
// must not outlive Bind.
func TestBind_SocketBornOwnerOnlyAndUmaskRestored(t *testing.T) {
	// Not t.TempDir(): its path embeds the test name and blows past
	// the 104-char sun_path limit on macOS.
	dir, err := os.MkdirTemp("", "zp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "ctl.sock")

	// A permissive umask makes a missing flip visible: without it the
	// socket would come out 0777.
	prev := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(prev) })

	s := NewControlServer(&Orchestrator{log: testLog()}, func() {}, testLog())
	if err := s.Bind(sock); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	t.Cleanup(func() { s.listener.Close() })

	fi, err := os.Lstat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode = %v, want a socket with 0600 perms", fi.Mode())
	}
	after := syscall.Umask(0)
	if after != 0 {
		t.Errorf("umask after Bind = %#o, want the caller's 0 restored", after)
	}
}

// Serve without Bind is a programming error, not a hang.
func TestServe_WithoutBindFails(t *testing.T) {
	s := NewControlServer(&Orchestrator{log: testLog()}, func() {}, testLog())
	if err := s.Serve(context.Background()); err == nil {
		t.Fatal("Serve without Bind: want error, got nil")
	}
}

// The log can shrink between the stat that sizes the read and the read
// itself (copy-and-truncate rotation). The result must be the bytes
// that were actually read, not the stat-sized buffer with a NUL tail.
func TestReadTail_FileShrankAfterStat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(path, []byte("aaa\nbbb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		statSize int64 // what the file measured before it was truncated
		want     string
	}{
		// Window starts at 0: everything left in the file comes back.
		{name: "partly truncated", statSize: 4000, want: "aaa\nbbb\n"},
		// Window starts past the new end: nothing is left to read.
		{name: "truncated below the window", statSize: 100_000, want: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			got, err := readTail(f, c.statSize, 8192)
			if err != nil {
				t.Fatalf("readTail: %v", err)
			}
			if strings.ContainsRune(got, 0) {
				t.Errorf("output is NUL-padded: %q", got)
			}
			if got != c.want {
				t.Errorf("readTail = %q, want %q", got, c.want)
			}
		})
	}
}

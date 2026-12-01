package entrypoint

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeNonExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestListScripts_Filtering(t *testing.T) {
	dir := t.TempDir()
	writeExec(t, filepath.Join(dir, "10-a.sh"), "#!/bin/sh\nexit 0\n")
	writeExec(t, filepath.Join(dir, "20-b.sh"), "#!/bin/sh\nexit 0\n")
	writeNonExec(t, filepath.Join(dir, "30-noexec.sh"), "#!/bin/sh\nexit 0\n")
	writeExec(t, filepath.Join(dir, ".hidden"), "#!/bin/sh\nexit 0\n")
	writeExec(t, filepath.Join(dir, "40-disabled.disabled"), "#!/bin/sh\nexit 0\n")

	got, err := listScripts(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(dir, "10-a.sh"),
		filepath.Join(dir, "20-b.sh"),
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestMergeEnvFile_Cases(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "env")
	content := strings.Join([]string{
		"FOO=bar",
		"",
		"# comment",
		"BAZ=value with spaces",
		"NOEQUALS",
		"=novalue",
		"INVALID-KEY=ignored",
		"UNICODE=héllo",
		"OVERRIDE=first",
		"OVERRIDE=second",
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	env := map[string]string{}
	if err := mergeEnvFile(env, path, log); err != nil {
		t.Fatal(err)
	}
	if env["FOO"] != "bar" {
		t.Errorf("FOO = %q", env["FOO"])
	}
	if env["BAZ"] != "value with spaces" {
		t.Errorf("BAZ = %q", env["BAZ"])
	}
	if env["UNICODE"] != "héllo" {
		t.Errorf("UNICODE = %q", env["UNICODE"])
	}
	if env["OVERRIDE"] != "second" {
		t.Errorf("OVERRIDE = %q (want last-wins)", env["OVERRIDE"])
	}
	if _, ok := env["INVALID-KEY"]; ok {
		t.Error("INVALID-KEY should not be set (hyphen)")
	}
	if _, ok := env["NOEQUALS"]; ok {
		t.Error("NOEQUALS should not be set (no =)")
	}
	logged := buf.String()
	if !strings.Contains(logged, "malformed env line") || !strings.Contains(logged, "invalid env key") {
		t.Errorf("expected warnings about malformed and invalid lines: %s", logged)
	}
}

// A value longer than bufio.Scanner's 64 KiB default (a certificate
// bundle, a JSON blob) is still a valid variable; only a line past
// maxEnvLine is refused, and then with its line number.
func TestMergeEnvFile_LongLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	big := strings.Repeat("x", 100<<10)
	if err := os.WriteFile(path, []byte("BIG="+big+"\nAFTER=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	if err := mergeEnvFile(env, path, discardLogger()); err != nil {
		t.Fatal(err)
	}
	if env["BIG"] != big || env["AFTER"] != "1" {
		t.Errorf("len(BIG) = %d, AFTER = %q", len(env["BIG"]), env["AFTER"])
	}

	huge := "A=1\nHUGE=" + strings.Repeat("x", maxEnvLine+1) + "\n"
	if err := os.WriteFile(path, []byte(huge), 0o644); err != nil {
		t.Fatal(err)
	}
	err := mergeEnvFile(map[string]string{}, path, discardLogger())
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("err = %v, want an error naming line 2", err)
	}
}

func TestMergeEnvFile_Missing(t *testing.T) {
	env := map[string]string{}
	if err := mergeEnvFile(env, "/nonexistent/path", discardLogger()); err != nil {
		t.Errorf("missing file should not error: %v", err)
	}
}

func TestRun_NoDir(t *testing.T) {
	tmp := t.TempDir()
	out, err := Run(context.Background(), Config{
		Dir:     filepath.Join(tmp, "does-not-exist"),
		EnvFile: filepath.Join(tmp, "env"),
		Logger:  discardLogger(),
	})
	if err != nil {
		t.Fatalf("missing dir should be a no-op: %v", err)
	}
	// env still includes container env (PATH etc.).
	if len(out) == 0 {
		t.Error("expected at least the container env")
	}
}

func TestRun_InitialEnv_VisibleToScriptsAndReturnedMerged(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "ep")
	envFile := filepath.Join(tmp, "env")
	// Script reads ZP_INITIAL from its env (proves InitialEnv reaches
	// the child) and writes ZP_FROM_SCRIPT to the env file (proves the
	// merge picks it up afterwards).
	writeExec(t, filepath.Join(dir, "10-check.sh"), `#!/bin/sh
set -e
test "$ZP_INITIAL" = "from-toml" || { echo "ZP_INITIAL=$ZP_INITIAL" >&2; exit 1; }
echo "ZP_FROM_SCRIPT=hello" >> "$1"
`)
	// Pass the env file as $1 by wrapping the call: easier to embed
	// the path in the script directly.
	if err := os.WriteFile(filepath.Join(dir, "10-check.sh"), []byte(`#!/bin/sh
set -e
test "$ZP_INITIAL" = "from-toml" || { echo "ZP_INITIAL=$ZP_INITIAL" >&2; exit 1; }
echo "ZP_FROM_SCRIPT=hello" >> "`+envFile+`"
`), 0o755); err != nil {
		t.Fatal(err)
	}

	out, err := Run(context.Background(), Config{
		Dir:           dir,
		EnvFile:       envFile,
		ScriptTimeout: 5 * time.Second,
		KillGrace:     500 * time.Millisecond,
		InitialEnv:    map[string]string{"ZP_INITIAL": "from-toml", "PATH": os.Getenv("PATH")},
		Logger:        discardLogger(),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := out["ZP_INITIAL"]; got != "from-toml" {
		t.Errorf("ZP_INITIAL = %q, want from-toml (InitialEnv must survive merge)", got)
	}
	if got := out["ZP_FROM_SCRIPT"]; got != "hello" {
		t.Errorf("ZP_FROM_SCRIPT = %q, want hello (env file must be merged in)", got)
	}
}

func TestRun_InitialEnv_EnvFileOverrides(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "ep")
	envFile := filepath.Join(tmp, "env")
	// InitialEnv sets OVERRIDE=initial; the script overwrites it via
	// the env file. Confirms script-set vars win over InitialEnv.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "10-override.sh"), []byte(`#!/bin/sh
echo "OVERRIDE=from-script" >> "`+envFile+`"
`), 0o755); err != nil {
		t.Fatal(err)
	}

	out, err := Run(context.Background(), Config{
		Dir:           dir,
		EnvFile:       envFile,
		ScriptTimeout: 5 * time.Second,
		KillGrace:     500 * time.Millisecond,
		InitialEnv:    map[string]string{"OVERRIDE": "initial", "PATH": os.Getenv("PATH")},
		Logger:        discardLogger(),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := out["OVERRIDE"]; got != "from-script" {
		t.Errorf("OVERRIDE = %q, want from-script (env file must override InitialEnv)", got)
	}
}

// A script that traps TERM and exits 0 must not convert a timeout
// into success: on_failure = "fail" has to fire anyway.
// A restarted container keeps its filesystem, env file included. Each
// boot must start from what the scripts write now, not from what they
// wrote last time.
func TestRun_EnvFileFromPreviousBootIsDiscarded(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "ep")
	envFile := filepath.Join(tmp, "env")
	flag := filepath.Join(tmp, "flag")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "10-env.sh"), []byte(`#!/bin/sh
echo "ZP_LIST=item:$ZP_LIST" >> "`+envFile+`"
if [ -e "`+flag+`" ]; then echo "ZP_FLAG=on" >> "`+envFile+`"; fi
`), 0o755); err != nil {
		t.Fatal(err)
	}
	boot := func(keep bool) map[string]string {
		t.Helper()
		out, err := Run(context.Background(), Config{
			Dir:           dir,
			EnvFile:       envFile,
			KeepEnvFile:   keep,
			ScriptTimeout: 5 * time.Second,
			KillGrace:     500 * time.Millisecond,
			InitialEnv:    map[string]string{"PATH": os.Getenv("PATH")},
			Logger:        discardLogger(),
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		return out
	}

	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if out := boot(false); out["ZP_LIST"] != "item:" || out["ZP_FLAG"] != "on" {
		t.Fatalf("first boot: ZP_LIST=%q ZP_FLAG=%q", out["ZP_LIST"], out["ZP_FLAG"])
	}
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	out := boot(false)
	if out["ZP_LIST"] != "item:" {
		t.Errorf("second boot: ZP_LIST = %q, want item: (the value grew from the previous boot's file)", out["ZP_LIST"])
	}
	if v, ok := out["ZP_FLAG"]; ok {
		t.Errorf("second boot: ZP_FLAG = %q, want unset (stale from the previous boot)", v)
	}

	// KeepEnvFile (machine mode): the file was handed over for this
	// boot and is read as it is.
	if err := os.WriteFile(envFile, []byte("ZP_HANDED_OVER=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := boot(true); out["ZP_HANDED_OVER"] != "1" {
		t.Errorf("KeepEnvFile: ZP_HANDED_OVER = %q, want 1", out["ZP_HANDED_OVER"])
	}
}

func TestRun_TimeoutWithCleanTrapExitStillFails(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "ep")
	writeExec(t, filepath.Join(dir, "10-trap.sh"), "#!/bin/sh\ntrap 'exit 0' TERM\nsleep 30\n")

	_, err := Run(context.Background(), Config{
		Dir:           dir,
		OnFailure:     Fail,
		ScriptTimeout: 200 * time.Millisecond,
		KillGrace:     2 * time.Second,
		Logger:        discardLogger(),
	})
	if err == nil {
		t.Fatal("expected timeout error despite trap exiting 0")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("error should name the timeout, got: %v", err)
	}
}

// Cancellation (docker stop during provisioning) aborts the whole
// sequence: remaining scripts must not run, even when the signaled
// script exits 0 and on_failure is "continue".
func TestRun_CancelAbortsSequence(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "ep")
	marker := filepath.Join(tmp, "marker")
	writeExec(t, filepath.Join(dir, "10-trap.sh"), "#!/bin/sh\ntrap 'exit 0' TERM\nsleep 30\n")
	writeExec(t, filepath.Join(dir, "20-after.sh"), "#!/bin/sh\ntouch "+marker+"\n")

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond) // let 10-trap.sh start
		cancel()
	}()
	_, err := Run(ctx, Config{
		Dir:           dir,
		OnFailure:     Continue, // must NOT override the stop request
		ScriptTimeout: 30 * time.Second,
		KillGrace:     2 * time.Second,
		Logger:        discardLogger(),
	})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Error("20-after.sh ran after cancellation; sequence must abort")
	}
}

func TestRun_TimeoutKills(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "ep")
	writeExec(t, filepath.Join(dir, "10-stuck.sh"), "#!/bin/sh\ntrap '' TERM\nsleep 30\n")

	start := time.Now()
	_, err := Run(context.Background(), Config{
		Dir:           dir,
		ScriptTimeout: 200 * time.Millisecond,
		KillGrace:     200 * time.Millisecond,
		Logger:        discardLogger(),
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("timeout took too long: %v", elapsed)
	}
}

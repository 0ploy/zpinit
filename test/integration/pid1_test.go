//go:build integration

package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The rest of this suite runs zpinit as an ordinary process, which
// cannot observe what only exists for PID 1. These tests run the real
// binary as PID 1 in a throwaway container. They need a docker CLI with
// a reachable daemon and skip otherwise: the zdev sandbox has none,
// the ubuntu CI runner does.

// pid1Container starts zpinit as PID 1 of an alpine container with the
// given services (file name under services/ -> TOML) and waits until
// one of them is RUNNING. It returns a docker runner, the container
// name and a reader for the container's logs.
func pid1Container(t *testing.T, services map[string]string) (docker func(args ...string) (string, error), name string, logs func() string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("docker PID 1 test is Linux-only")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not on PATH")
	}
	if out, err := exec.Command("docker", "info").CombinedOutput(); err != nil {
		t.Skipf("docker daemon unavailable: %v\n%s", err, out)
	}

	// Static binaries: the TestMain ones may be cgo-linked against the
	// host's glibc, which an alpine (musl) container cannot load.
	dir := t.TempDir()
	bins := map[string]string{}
	for _, bin := range []string{"zpinit", "zpctl"} {
		path := filepath.Join(dir, bin)
		build := exec.Command("go", "build", "-o", path, "../../cmd/"+bin)
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", bin, err, out)
		}
		bins[bin] = path
	}

	cfg := filepath.Join(dir, "etc")
	for file, toml := range services {
		writeFile(t, filepath.Join(cfg, "services", file), toml)
	}
	if err := os.Chmod(cfg, 0o755); err != nil {
		t.Fatal(err)
	}

	name = fmt.Sprintf("zpinit-it-%d-%d", os.Getpid(), time.Now().UnixNano())
	docker = func(args ...string) (string, error) {
		out, err := exec.Command("docker", args...).CombinedOutput()
		return string(out), err
	}
	t.Cleanup(func() { _, _ = docker("rm", "-f", name) })

	if out, err := docker("run", "-d", "--name", name,
		"-v", bins["zpinit"]+":/usr/local/bin/zpinit:ro",
		"-v", bins["zpctl"]+":/usr/local/bin/zpctl:ro",
		"-v", cfg+":/etc/zpinit:ro",
		"alpine:3.20", "zpinit"); err != nil {
		t.Fatalf("docker run: %v\n%s", err, out)
	}
	logs = func() string {
		out, _ := docker("logs", name)
		return out
	}

	// zpinit really is PID 1 in there, and the control socket works.
	deadline := time.Now().Add(15 * time.Second)
	var status string
	for time.Now().Before(deadline) {
		out, err := docker("exec", name, "zpctl", "status")
		status = out
		if err == nil && strings.Contains(out, "RUNNING") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(status, "RUNNING") {
		t.Fatalf("no service RUNNING inside the container; status:\n%s\nlogs:\n%s", status, logs())
	}
	if out, err := docker("exec", name, "cat", "/proc/1/comm"); err != nil || strings.TrimSpace(out) != "zpinit" {
		t.Errorf("/proc/1/comm = %q (%v), want zpinit", strings.TrimSpace(out), err)
	}
	return docker, name, logs
}

// Orphaned grandchildren are reparented to zpinit (and reaped there),
// and the container ends with zpinit's exit code.
func TestPID1InContainer(t *testing.T) {
	// app double-forks a short-lived grandchild: the subshell forks
	// `sleep`, exits, and the sleep is reparented to PID 1. When it ends
	// half a second later only PID 1 can reap it.
	docker, name, logs := pid1Container(t, map[string]string{"10_app.toml": `
command = ["/bin/sh", "-c", "(sleep 0.5 &); exec sleep 60"]
restart = "always"
stop_timeout = "3s"
`})

	// The orphaned grandchild gets reaped by zpinit, not left a zombie.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(logs(), "reaped orphan") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(logs(), "reaped orphan") {
		t.Errorf("orphaned grandchild was never reaped; logs:\n%s", logs())
	}
	if out, _ := docker("exec", name, "sh", "-c", "grep -l '^State:.Z' /proc/[0-9]*/status 2>/dev/null | wc -l"); strings.TrimSpace(out) != "0" {
		t.Errorf("zombies left in the container: %s", strings.TrimSpace(out))
	}

	// docker stop (SIGTERM to PID 1) is a clean exit 0 inside the stop
	// budget, which is what an orchestrator keys on.
	start := time.Now()
	if out, err := docker("stop", "-t", "10", name); err != nil {
		t.Fatalf("docker stop: %v\n%s", err, out)
	}
	if el := time.Since(start); el > 8*time.Second {
		t.Errorf("docker stop took %v; graceful shutdown should be well inside the 10s budget", el)
	}
	out, err := docker("inspect", "-f", "{{.State.ExitCode}}", name)
	if err != nil || strings.TrimSpace(out) != "0" {
		t.Errorf("container exit code = %q (%v), want 0; logs:\n%s", strings.TrimSpace(out), err, logs())
	}
}

// Starting a service under another user must not cost root its view of
// PID 1 in /proc: the child's uid switch happens in zpinit's address
// space and leaves it non-dumpable unless zpinit undoes that. A
// `docker exec` has no CAP_SYS_PTRACE, so it sees exactly what tools
// inside the container see.
func TestPID1StaysReadableWithUserService(t *testing.T) {
	docker, name, logs := pid1Container(t, map[string]string{"10_app.toml": `
command = ["/bin/sleep", "60"]
user = "nobody"
restart = "always"
stop_timeout = "3s"
`})

	if out, err := docker("exec", name, "sh", "-c", "ps -o user,comm | grep sleep"); err != nil || !strings.Contains(out, "nobody") {
		t.Fatalf("the service does not run as nobody: %q (%v); logs:\n%s", out, err, logs())
	}
	readable := func(when string) {
		t.Helper()
		for _, check := range []string{"cat /proc/1/environ >/dev/null", "readlink /proc/1/exe"} {
			if out, err := docker("exec", name, "sh", "-c", check); err != nil {
				t.Errorf("%s: `%s` failed: %v\n%s", when, check, err, out)
			}
		}
	}
	readable("after boot")

	// Every start of such a service flips the flag again.
	if out, err := docker("exec", name, "zpctl", "restart", "--wait", "app"); err != nil {
		t.Fatalf("zpctl restart: %v\n%s", err, out)
	}
	readable("after a restart")
}

// A service's readiness probe and reload_command run as the service
// does: its user and its cwd, not zpinit's root. And like the service
// spawn itself, neither may cost root its view of PID 1.
func TestProbeAndReloadCommandRunAsServiceUser(t *testing.T) {
	docker, name, logs := pid1Container(t, map[string]string{"10_app.toml": `
command = ["/bin/sleep", "60"]
user = "nobody"
cwd = "/tmp"
restart = "always"
stop_timeout = "3s"
reload_command = ["/bin/sh", "-c", "id -un > reload.who"]

[ready]
command = ["/bin/sh", "-c", "id -un > probe.who"]
interval = "100ms"
timeout = "10s"
`})

	// Relative paths: the files land in /tmp only if the command ran
	// in the service's cwd.
	who := func(file string) string {
		t.Helper()
		var out string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var err error
			if out, err = docker("exec", name, "cat", "/tmp/"+file); err == nil && strings.TrimSpace(out) != "" {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		return strings.TrimSpace(out)
	}
	if got := who("probe.who"); got != "nobody" {
		t.Errorf("readiness probe ran as %q, want nobody; logs:\n%s", got, logs())
	}
	if out, err := docker("exec", name, "zpctl", "reload", "app"); err != nil {
		t.Fatalf("zpctl reload: %v\n%s", err, out)
	}
	if got := who("reload.who"); got != "nobody" {
		t.Errorf("reload_command ran as %q, want nobody; logs:\n%s", got, logs())
	}
	for _, check := range []string{"cat /proc/1/environ >/dev/null", "readlink /proc/1/exe"} {
		if out, err := docker("exec", name, "sh", "-c", check); err != nil {
			t.Errorf("`%s` failed: %v\n%s", check, err, out)
		}
	}
}

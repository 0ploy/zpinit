//go:build integration

package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// In-place upgrade (`zpctl upgrade`). Most of these run zpinit as an
// ordinary process, where its services carry the parent-death signal
// unless they opt out, so every service here sets `pdeathsig = false`.
// The PID 1 behavior (no opt-out needed) is tested in a container at
// the bottom.

var (
	upgradeBinMu sync.Mutex
	upgradeBins  = map[string]string{}
)

// upgradeBin builds (once per variant) a zpinit that reports ver and
// carries the given takeover fault, see main.upgradeTestFault. Variants
// differ in content, which is what makes one an upgrade of another.
func upgradeBin(t *testing.T, ver, fault string, static bool) string {
	t.Helper()
	upgradeBinMu.Lock()
	defer upgradeBinMu.Unlock()
	key := fmt.Sprintf("%s|%s|%v", ver, fault, static)
	if p, ok := upgradeBins[key]; ok {
		return p
	}
	// Next to the TestMain binaries, so one directory holds them all.
	path := filepath.Join(filepath.Dir(zpinitBin), fmt.Sprintf("zpinit-variant-%d", len(upgradeBins)))
	build := exec.Command("go", "build",
		"-ldflags", "-X main.version="+ver+" -X main.upgradeTestFault="+fault,
		"-o", path, "../../cmd/zpinit")
	if static {
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
	}
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build zpinit %s: %v\n%s", key, err, out)
	}
	upgradeBins[key] = path
	return path
}

// installBin puts src at dst the way a config management tool does:
// written next to it, then renamed over it. Overwriting a running
// binary in place fails with ETXTBSY.
func installBin(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	tmp := dst + ".new"
	if err := os.WriteFile(tmp, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatal(err)
	}
}

// upgradeRig is a zpinit started from its own copy of a binary, so the
// test can replace that copy.
type upgradeRig struct {
	t      *testing.T
	cfg    string
	socket string
	bin    string
	zp     *exec.Cmd
	out    *lockedBuffer
	zpctl  func(args ...string) (string, int)
	exited chan struct{}
	pids   []int
}

// startUpgradeRig writes the config (files: path under the config dir
// -> content; a path under entrypoint.d/ is made executable), installs
// firstBin and starts it, with args after `--config DIR`.
func startUpgradeRig(t *testing.T, firstBin string, files map[string]string, args ...string) *upgradeRig {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("in-place upgrade is Linux-only")
	}
	r := &upgradeRig{
		t:      t,
		cfg:    t.TempDir(),
		socket: filepath.Join(t.TempDir(), "zpinit.sock"),
		bin:    filepath.Join(t.TempDir(), "zpinit"),
		out:    &lockedBuffer{},
		exited: make(chan struct{}),
	}
	writeFile(t, filepath.Join(r.cfg, "zpinit.toml"), fmt.Sprintf("control_socket = %q\n", r.socket))
	for name, content := range files {
		content = strings.ReplaceAll(content, "@CFG@", r.cfg)
		switch {
		case name == "zpinit.toml":
			// Extra global keys; the socket line stays.
			writeFile(t, filepath.Join(r.cfg, name), fmt.Sprintf("control_socket = %q\n%s", r.socket, content))
		case strings.HasPrefix(name, "entrypoint.d/"):
			writeExec(t, filepath.Join(r.cfg, name), content)
		default:
			writeFile(t, filepath.Join(r.cfg, name), content)
		}
	}
	installBin(t, firstBin, r.bin)

	r.zp = exec.Command(r.bin, append([]string{"--config", r.cfg}, args...)...)
	r.zp.Env = append(os.Environ(), "ZPINIT_ENV_FILE="+filepath.Join(r.cfg, "env"))
	r.zp.Stdout, r.zp.Stderr = r.out, r.out
	if err := r.zp.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = r.zp.Wait()
		close(r.exited)
	}()
	t.Cleanup(func() {
		// SIGTERM first: a graceful stop takes the services along. They
		// have pdeathsig = false, so a zpinit that is simply killed
		// leaves them behind; those are swept up below.
		_ = r.zp.Process.Signal(syscall.SIGTERM)
		select {
		case <-r.exited:
		case <-time.After(10 * time.Second):
			_ = r.zp.Process.Kill()
			<-r.exited
		}
		for _, pid := range r.pids {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		if t.Failed() {
			t.Logf("zpinit output:\n%s", r.out.String())
		}
	})
	if !waitForSocket(t, r.socket, 5*time.Second) {
		t.Fatalf("control socket never appeared; output:\n%s", r.out.String())
	}
	r.zpctl = zpctlRunner(t, r.socket)
	return r
}

// pid returns a running service's PID and remembers it for cleanup.
func (r *upgradeRig) pid(name string) int {
	r.t.Helper()
	var last string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		out, code := r.zpctl("pid", name)
		last = out
		if pid, err := strconv.Atoi(strings.TrimSpace(out)); code == 0 && err == nil && pid > 0 {
			r.pids = append(r.pids, pid)
			return pid
		}
	}
	r.t.Fatalf("no PID for %s: %s\noutput:\n%s", name, last, r.out.String())
	return 0
}

func (r *upgradeRig) state(name string) string {
	out, _ := r.zpctl("status")
	return stateOfRow(out, name)
}

func (r *upgradeRig) waitState(name, want string) {
	r.t.Helper()
	if _, ok := waitForStateRow(r.zpctl, name, want, 10*time.Second); !ok {
		out, _ := r.zpctl("status")
		r.t.Fatalf("%s never reached %s; status:\n%s\noutput:\n%s", name, want, out, r.out.String())
	}
}

// exe is the binary the zpinit process is running right now.
func (r *upgradeRig) exe() string {
	p, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", r.zp.Process.Pid))
	return p
}

func (r *upgradeRig) alive() bool {
	select {
	case <-r.exited:
		return false
	default:
		return true
	}
}

func processAlive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// "pid (comm) state ...": a zombie is not alive.
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	return len(f) > 0 && f[0] != "Z"
}

const upgradeSleeper = `
command = ["sleep", "300"]
restart = "always"
stop_timeout = "2s"
pdeathsig = false
`

// The whole point: the binary changes, the PID and every service stay,
// and the new image supervises them like the old one did.
func TestUpgradeKeepsServicesRunning(t *testing.T) {
	v1, v2 := upgradeBin(t, "v1", "", false), upgradeBin(t, "v2", "", false)
	marker := filepath.Join(t.TempDir(), "probe")
	r := startUpgradeRig(t, v1, map[string]string{
		// entrypoint.d runs once, at boot. What it exported has to
		// reach a service the NEW image starts.
		"entrypoint.d/10-env.sh": "#!/bin/sh\necho FROM_SCRIPT=yes >> \"$ZPINIT_ENV_FILE\"\necho ran >> @CFG@/entrypoint.ran\n",
		"services/10_a.toml":     upgradeSleeper,
		// Records its environment and its open descriptors on every
		// start, then sleeps.
		"services/20_probe.toml": fmt.Sprintf(`
command = ["/bin/sh", "-c", "{ echo FROM_SCRIPT=$FROM_SCRIPT; ls /proc/$$/fd | tr '\\n' ' '; echo; } >> %s; exec sleep 300"]
restart = "always"
stop_timeout = "2s"
pdeathsig = false
`, marker),
		// A one-off that has finished, and a service stopped by hand:
		// both states must come out the other side as they went in.
		"services/30_oneoff.toml": `
command = ["true"]
restart = "never"
pdeathsig = false
`,
		"services/40_parked.toml": upgradeSleeper,
	})
	r.waitState("a", "RUNNING")
	r.waitState("probe", "RUNNING")
	r.waitState("oneoff", "EXITED")
	if out, code := r.zpctl("stop", "parked"); code != 0 {
		t.Fatalf("stop parked: %s", out)
	}
	r.waitState("parked", "STOPPED")
	pidA, pidProbe := r.pid("a"), r.pid("probe")
	sockBefore, err := os.Stat(r.socket)
	if err != nil {
		t.Fatal(err)
	}

	installBin(t, v2, r.bin)
	out, code := r.zpctl("upgrade")
	if code != 0 {
		t.Fatalf("upgrade exit %d: %s\noutput:\n%s", code, out, r.out.String())
	}
	// The new image serves the socket the old one bound. Binding a new
	// one would replace the file, and would mean a moment without one.
	if sockAfter, err := os.Stat(r.socket); err != nil || !os.SameFile(sockBefore, sockAfter) {
		t.Errorf("the control socket was bound again during the upgrade (%v)", err)
	}
	if !strings.Contains(out, "upgraded: zpinit v1 -> v2") {
		t.Errorf("upgrade output = %q, want the version change", out)
	}
	if !r.alive() {
		t.Fatalf("zpinit exited during the upgrade; output:\n%s", r.out.String())
	}
	if strings.HasSuffix(r.exe(), "(deleted)") {
		t.Errorf("zpinit still runs the replaced binary: %s", r.exe())
	}

	// Same children, same states.
	if got := r.pid("a"); got != pidA {
		t.Errorf("a has PID %d after the upgrade, was %d", got, pidA)
	}
	if got := r.pid("probe"); got != pidProbe {
		t.Errorf("probe has PID %d after the upgrade, was %d", got, pidProbe)
	}
	for name, want := range map[string]string{"a": "RUNNING", "probe": "RUNNING", "oneoff": "EXITED", "parked": "STOPPED"} {
		if got := r.state(name); got != want {
			t.Errorf("%s is %s after the upgrade, want %s", name, got, want)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(r.cfg, "entrypoint.ran")); strings.Count(string(data), "ran") != 1 {
		t.Errorf("entrypoint.d ran %d times, want once", strings.Count(string(data), "ran"))
	}
	if out, code := r.zpctl("reread"); code != 0 || !strings.Contains(out, "no changes") {
		t.Errorf("reread after the upgrade: exit %d: %s", code, out)
	}

	// The new image reaps and restarts an inherited child that dies...
	if err := syscall.Kill(pidProbe, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if !waitForRunningPIDChange(r.zpctl, "probe", strconv.Itoa(pidProbe), 10*time.Second) {
		t.Fatalf("probe was not restarted by the new image; output:\n%s", r.out.String())
	}
	r.pid("probe")
	// ...and the child it starts has the boot-time script env and no
	// descriptor it should not have.
	data, ok := waitFileContains(marker, "\n", 5*time.Second)
	for deadline := time.Now().Add(5 * time.Second); strings.Count(data, "FROM_SCRIPT") < 2 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(marker)
		data = string(b)
	}
	lines := strings.Split(strings.TrimSpace(data), "\n")
	if !ok || len(lines) != 4 {
		t.Fatalf("probe wrote %q, want two starts", data)
	}
	if lines[2] != "FROM_SCRIPT=yes" {
		t.Errorf("probe started by the new image got %q, want FROM_SCRIPT=yes", lines[2])
	}
	if strings.TrimSpace(lines[1]) != strings.TrimSpace(lines[3]) {
		t.Errorf("open descriptors differ: started by v1 %q, started by v2 %q (a handover descriptor leaked)", lines[1], lines[3])
	}

	// Operator verbs work on inherited and on stopped services.
	if out, code := r.zpctl("restart", "a"); code != 0 {
		t.Errorf("restart a: %s", out)
	}
	if out, code := r.zpctl("start", "parked"); code != 0 {
		t.Errorf("start parked: %s", out)
	}
	r.waitState("parked", "RUNNING")
	pidA2, pidParked := r.pid("a"), r.pid("parked")

	// A graceful stop still ends everything.
	_ = r.zp.Process.Signal(syscall.SIGTERM)
	select {
	case <-r.exited:
	case <-time.After(10 * time.Second):
		t.Fatalf("zpinit did not stop; output:\n%s", r.out.String())
	}
	if c := r.zp.ProcessState.ExitCode(); c != 0 {
		t.Errorf("zpinit exit code %d after SIGTERM, want 0", c)
	}
	for _, pid := range []int{pidA2, pidParked} {
		if processAlive(pid) {
			t.Errorf("service process %d survived the shutdown", pid)
		}
	}
}

// Upgrading twice in a row works, and running it without a new binary
// in place changes nothing.
func TestUpgradeTwiceAndNoop(t *testing.T) {
	v1, v2, v3 := upgradeBin(t, "v1", "", false), upgradeBin(t, "v2", "", false), upgradeBin(t, "v3", "", false)
	r := startUpgradeRig(t, v1, map[string]string{"services/10_a.toml": upgradeSleeper})
	r.waitState("a", "RUNNING")
	pid := r.pid("a")

	if out, code := r.zpctl("upgrade"); code != 0 || !strings.Contains(out, "nothing to do") {
		t.Fatalf("upgrade with the same binary: exit %d: %s", code, out)
	}
	openFDs := func() int {
		// Let the reply connection and the last zpctl go first.
		time.Sleep(300 * time.Millisecond)
		entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", r.zp.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	var fdsAfterFirst int
	for i, step := range []struct{ bin, want string }{{v2, "v1 -> v2"}, {v3, "v2 -> v3"}} {
		installBin(t, step.bin, r.bin)
		if out, code := r.zpctl("upgrade"); code != 0 || !strings.Contains(out, step.want) {
			t.Fatalf("upgrade %s: exit %d: %s\noutput:\n%s", step.want, code, out, r.out.String())
		}
		if got := r.pid("a"); got != pid {
			t.Fatalf("a has PID %d after %s, was %d", got, step.want, pid)
		}
		// Every upgrade passes descriptors through the exec. None may
		// stay behind, or each upgrade would cost zpinit a few more.
		if n := openFDs(); i == 0 {
			fdsAfterFirst = n
		} else if n > fdsAfterFirst {
			t.Errorf("zpinit has %d open descriptors after the second upgrade, %d after the first", n, fdsAfterFirst)
		}
	}
	// A path can be named, and a second run finds nothing to do.
	if out, code := r.zpctl("upgrade", r.bin); code != 0 || !strings.Contains(out, "nothing to do") {
		t.Errorf("upgrade PATH after upgrading: exit %d: %s", code, out)
	}
}

// Replicas, a service waiting to respawn and one that gave up all cross
// the upgrade in the state they were in.
func TestUpgradeCarriesReplicasAndCrashStates(t *testing.T) {
	v1, v2 := upgradeBin(t, "v1", "", false), upgradeBin(t, "v2", "", false)
	r := startUpgradeRig(t, v1, map[string]string{
		"services/10_pool.toml": upgradeSleeper + "replicas = 3\n",
		// Exits at once, with a backoff long enough to still be waiting.
		"services/20_flappy.toml": `
command = ["false"]
restart = "always"
backoff_initial = "60s"
backoff_max = "60s"
on_boot_failure = "continue"
pdeathsig = false
`,
		"services/30_dead.toml": `
command = ["false"]
restart = "always"
backoff_initial = "10ms"
backoff_max = "10ms"
max_consecutive_crashes = 2
on_boot_failure = "continue"
pdeathsig = false
`,
	})
	for _, n := range []string{"pool/0", "pool/1", "pool/2"} {
		r.waitState(n, "RUNNING")
	}
	r.waitState("flappy", "BACKOFF")
	r.waitState("dead", "FATAL")
	pids := []int{r.pid("pool/0"), r.pid("pool/1"), r.pid("pool/2")}

	installBin(t, v2, r.bin)
	if out, code := r.zpctl("upgrade"); code != 0 {
		t.Fatalf("upgrade exit %d: %s\noutput:\n%s", code, out, r.out.String())
	}
	for i, n := range []string{"pool/0", "pool/1", "pool/2"} {
		if got := r.pid(n); got != pids[i] {
			t.Errorf("%s has PID %d after the upgrade, was %d", n, got, pids[i])
		}
	}
	if got := r.state("dead"); got != "FATAL" {
		t.Errorf("dead is %s after the upgrade, want FATAL", got)
	}
	// The backoff clock starts over (timers do not cross the exec), but
	// the service is still one that is waiting to be respawned.
	if got := r.state("flappy"); got != "BACKOFF" && got != "STARTING" && got != "RUNNING" {
		t.Errorf("flappy is %s after the upgrade, want it still cycling", got)
	}
}

// helperBin builds a one-file Go program and returns the binary. The
// stand-ins for "a new binary that is not a zpinit" have to be real
// programs: the pre-flight check execs the file by descriptor, and a
// script started that way cannot even open itself, so it would be
// refused for the wrong reason.
func helperBin(t *testing.T, name, body string) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte("package main\n\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, name)
	build := exec.Command("go", "build", "-o", out, src)
	build.Dir = dir
	build.Env = append(os.Environ(), "GO111MODULE=off", "GOFLAGS=")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build helper %s: %v\n%s", name, err, b)
	}
	return out
}

// A file at the path that is not a zpinit is turned down before
// anything changes, whatever it is.
func TestUpgradeRefusesWhatIsNotZpinit(t *testing.T) {
	v1 := upgradeBin(t, "v1", "", false)
	r := startUpgradeRig(t, v1, map[string]string{"services/10_a.toml": upgradeSleeper})
	r.waitState("a", "RUNNING")
	pid := r.pid("a")

	script := filepath.Join(t.TempDir(), "script")
	writeExec(t, script, "#!/bin/sh\nexit 0\n")
	garbage := filepath.Join(t.TempDir(), "garbage")
	writeExec(t, garbage, "this is not a program\n")

	for _, tc := range []struct{ name, bin, want string }{
		// Exits 0 and says nothing: the case an exit-status-only check
		// would wave through, after which PID 1 would be a program that
		// exits at once.
		{"silent success", helperBin(t, "quiet", "func main() {}\n"), "no valid answer to --upgrade-check"},
		// Even the right words are not enough without the format.
		{"impostor", helperBin(t, "impostor", "import \"fmt\"\n\nfunc main() { fmt.Println(\"zpinit-upgrade-check ok\") }\n"), "no valid answer to --upgrade-check"},
		{"failure", helperBin(t, "failing", "import (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc main() { fmt.Fprintln(os.Stderr, \"no thanks\"); os.Exit(3) }\n"), "exit status 3: no thanks"},
		{"script", script, "pre-flight check"},
		{"not a program", garbage, "could not be started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installBin(t, tc.bin, r.bin)
			out, code := r.zpctl("upgrade")
			if code != 1 || !strings.Contains(out, "upgrade refused") || !strings.Contains(out, tc.want) {
				t.Fatalf("upgrade: exit %d: %s\nwant a refusal mentioning %q", code, out, tc.want)
			}
			if !r.alive() {
				t.Fatalf("zpinit died; output:\n%s", r.out.String())
			}
			if got := r.pid("a"); got != pid {
				t.Errorf("a has PID %d, was %d", got, pid)
			}
		})
	}
	// Still fully in charge: a crash is noticed and repaired.
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if !waitForRunningPIDChange(r.zpctl, "a", strconv.Itoa(pid), 10*time.Second) {
		t.Errorf("a was not restarted after the refused upgrades; output:\n%s", r.out.String())
	}
	r.pid("a")
}

// A new binary that passes the pre-flight check and then cannot take
// over hands PID 1 back to the old one, which carries on.
func TestUpgradeRollsBack(t *testing.T) {
	for _, fault := range []string{"takeover-error", "takeover-panic"} {
		t.Run(fault, func(t *testing.T) {
			v1, bad, v3 := upgradeBin(t, "v1", "", false), upgradeBin(t, "v2-broken", fault, false), upgradeBin(t, "v3", "", false)
			r := startUpgradeRig(t, v1, map[string]string{"services/10_a.toml": upgradeSleeper})
			r.waitState("a", "RUNNING")
			pid := r.pid("a")

			installBin(t, bad, r.bin)
			out, code := r.zpctl("upgrade")
			if code != 1 || !strings.Contains(out, "rolled back") || !strings.Contains(out, "zpinit v1 is still running") {
				t.Fatalf("upgrade to a broken binary: exit %d: %s\noutput:\n%s", code, out, r.out.String())
			}
			if !r.alive() {
				t.Fatalf("zpinit died; output:\n%s", r.out.String())
			}
			if got := r.pid("a"); got != pid {
				t.Errorf("a has PID %d after the rollback, was %d", got, pid)
			}
			// The old image is whole again: it restarts a dead child...
			_ = syscall.Kill(pid, syscall.SIGKILL)
			if !waitForRunningPIDChange(r.zpctl, "a", strconv.Itoa(pid), 10*time.Second) {
				t.Fatalf("a was not restarted after the rollback; output:\n%s", r.out.String())
			}
			pid = r.pid("a")
			// ...and can be upgraded properly afterwards.
			installBin(t, v3, r.bin)
			if out, code := r.zpctl("upgrade"); code != 0 || !strings.Contains(out, "v1 -> v3") {
				t.Fatalf("upgrade after the rollback: exit %d: %s\noutput:\n%s", code, out, r.out.String())
			}
			if got := r.pid("a"); got != pid {
				t.Errorf("a has PID %d after the second upgrade, was %d", got, pid)
			}
		})
	}
}

// When even the rollback fails, zpinit stays alive and so do the
// services. Nothing supervises them any more, but nothing was killed.
func TestUpgradeDegradedKeepsEverythingAlive(t *testing.T) {
	v1 := upgradeBin(t, "v1-norollback", "rollback-error", false)
	bad := upgradeBin(t, "v2-broken", "takeover-error", false)
	r := startUpgradeRig(t, v1, map[string]string{"services/10_a.toml": upgradeSleeper})
	r.waitState("a", "RUNNING")
	pid := r.pid("a")

	installBin(t, bad, r.bin)
	out, code := r.zpctl("upgrade")
	if code != 1 || !strings.Contains(out, "could not be rolled back") {
		t.Fatalf("upgrade: exit %d: %s\noutput:\n%s", code, out, r.out.String())
	}
	time.Sleep(300 * time.Millisecond)
	if !r.alive() {
		t.Fatalf("zpinit died; output:\n%s", r.out.String())
	}
	if !processAlive(pid) {
		t.Errorf("service process %d died", pid)
	}
	if !strings.Contains(r.out.String(), "DEGRADED") {
		t.Errorf("no DEGRADED line in the log:\n%s", r.out.String())
	}
	// A stop still takes the services down with it.
	_ = r.zp.Process.Signal(syscall.SIGTERM)
	select {
	case <-r.exited:
	case <-time.After(15 * time.Second):
		t.Fatalf("degraded zpinit did not stop; output:\n%s", r.out.String())
	}
	if processAlive(pid) {
		t.Errorf("service process %d survived the stop", pid)
	}
}

// An edit that has not been applied blocks the upgrade, because the
// new image is handed the disk's configuration as the running one.
func TestUpgradeRefusesUnappliedConfig(t *testing.T) {
	v1, v2 := upgradeBin(t, "v1", "", false), upgradeBin(t, "v2", "", false)
	r := startUpgradeRig(t, v1, map[string]string{"services/10_a.toml": upgradeSleeper})
	r.waitState("a", "RUNNING")
	installBin(t, v2, r.bin)

	writeFile(t, filepath.Join(r.cfg, "services", "10_a.toml"), upgradeSleeper+"stop_signal = \"INT\"\n")
	out, code := r.zpctl("upgrade")
	if code != 1 || !strings.Contains(out, "10_a.toml changed") || !strings.Contains(out, "zpctl update") {
		t.Fatalf("upgrade with a pending edit: exit %d: %s", code, out)
	}
	writeFile(t, filepath.Join(r.cfg, "services", "20_b.toml"), upgradeSleeper)
	if out, code := r.zpctl("upgrade"); code != 1 || !strings.Contains(out, "20_b.toml was added") {
		t.Fatalf("upgrade with a pending add: exit %d: %s", code, out)
	}

	if out, code := r.zpctl("update"); code != 0 {
		t.Fatalf("update: %s", out)
	}
	r.waitState("a", "RUNNING")
	r.waitState("b", "RUNNING")
	pidA, pidB := r.pid("a"), r.pid("b")
	// update returns before its added services have booted; the
	// upgrade waits for that rather than orphan a queued boot.
	var last string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if last, code = r.zpctl("upgrade"); code == 0 {
			break
		}
		if !strings.Contains(last, "not possible right now") {
			break
		}
	}
	if code != 0 {
		t.Fatalf("upgrade after update: exit %d: %s\noutput:\n%s", code, last, r.out.String())
	}
	if r.pid("a") != pidA || r.pid("b") != pidB {
		t.Errorf("PIDs changed across the upgrade")
	}
}

// Outside PID 1 a service that kept the parent-death signal would be
// killed by the exec. The upgrade says so instead of doing it.
func TestUpgradeRefusesToKillPdeathsigServices(t *testing.T) {
	v1, v2 := upgradeBin(t, "v1", "", false), upgradeBin(t, "v2", "", false)
	r := startUpgradeRig(t, v1, map[string]string{
		"services/10_a.toml": upgradeSleeper,
		"services/20_tied.toml": `
command = ["sleep", "300"]
restart = "always"
stop_timeout = "2s"
`,
	})
	r.waitState("a", "RUNNING")
	r.waitState("tied", "RUNNING")
	pid := r.pid("tied")
	installBin(t, v2, r.bin)
	out, code := r.zpctl("upgrade")
	if code != 1 || !strings.Contains(out, "tied would be killed") {
		t.Fatalf("upgrade: exit %d: %s", code, out)
	}
	if got := r.pid("tied"); got != pid || !processAlive(pid) {
		t.Errorf("tied was touched: PID %d, was %d", got, pid)
	}
	// This refusal comes late, after reaping was stopped and every
	// runner parked. All of that has to be undone: a child that dies
	// now is still noticed and restarted.
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if !waitForRunningPIDChange(r.zpctl, "tied", strconv.Itoa(pid), 10*time.Second) {
		t.Errorf("tied was not restarted after the refused upgrade; output:\n%s", r.out.String())
	}
	r.pid("tied")
	if out, code := r.zpctl("restart", "a"); code != 0 {
		t.Errorf("restart a after the refused upgrade: %s", out)
	}
	r.pid("a")
}

// exit_code_from keeps working: the service the container exists for
// still ends it, with its exit code, after the image under it changed.
func TestUpgradeKeepsExitCodeFrom(t *testing.T) {
	v1, v2 := upgradeBin(t, "v1", "", false), upgradeBin(t, "v2", "", false)
	r := startUpgradeRig(t, v1, map[string]string{
		"zpinit.toml":        "exit_code_from = \"worker\"\n",
		"services/10_a.toml": upgradeSleeper,
		"services/20_worker.toml": `
command = ["/bin/sh", "-c", "trap 'exit 7' USR1; while :; do sleep 0.1; done"]
restart = "never"
stop_timeout = "2s"
pdeathsig = false
`,
	})
	r.waitState("a", "RUNNING")
	r.waitState("worker", "RUNNING")
	pid := r.pid("a")
	r.pid("worker")
	installBin(t, v2, r.bin)
	if out, code := r.zpctl("upgrade"); code != 0 {
		t.Fatalf("upgrade exit %d: %s\noutput:\n%s", code, out, r.out.String())
	}
	if out, code := r.zpctl("signal", "worker", "USR1"); code != 0 {
		t.Fatalf("signal worker: %s", out)
	}
	select {
	case <-r.exited:
	case <-time.After(10 * time.Second):
		t.Fatalf("zpinit did not follow the worker down; output:\n%s", r.out.String())
	}
	if c := r.zp.ProcessState.ExitCode(); c != 7 {
		t.Errorf("zpinit exit code %d, want the worker's 7", c)
	}
	if processAlive(pid) {
		t.Errorf("a (PID %d) survived the shutdown", pid)
	}
}

// pidsWithArg lists live processes whose command line contains arg as
// one whole argument.
func pidsWithArg(arg string) []int {
	entries, _ := os.ReadDir("/proc")
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err != nil {
			continue
		}
		for _, a := range strings.Split(string(b), "\x00") {
			if a == arg {
				out = append(out, pid)
				break
			}
		}
	}
	return out
}

// Upgrades back and forth while a service is being killed over and
// over, so that exits land in every phase of the switch: before the
// runners are parked, while they are, and as zombies carried through
// the exec. Whatever the timing, zpinit must come out alive with
// exactly one copy of each service, and it must be the copy it knows.
func TestUpgradeUnderChurn(t *testing.T) {
	v1, v2 := upgradeBin(t, "v1", "", false), upgradeBin(t, "v2", "", false)
	tag := fmt.Sprintf("3%05d.5", os.Getpid()%100000)
	r := startUpgradeRig(t, v1, map[string]string{
		"services/10_steady.toml": upgradeSleeper,
		"services/20_churn.toml": fmt.Sprintf(`
command = ["sleep", %q]
restart = "always"
backoff_initial = "5ms"
backoff_max = "20ms"
max_consecutive_crashes = 0
stop_timeout = "2s"
pdeathsig = false
`, tag),
	})
	r.waitState("steady", "RUNNING")
	steady := r.pid("steady")

	stop, killerDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(killerDone)
		for {
			select {
			case <-stop:
				return
			case <-time.After(7 * time.Millisecond):
			}
			for _, pid := range pidsWithArg(tag) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}()

	const want = 14
	upgrades, postponed := 0, 0
	bins := []string{v2, v1}
	for deadline := time.Now().Add(90 * time.Second); upgrades < want && time.Now().Before(deadline); {
		installBin(t, bins[upgrades%2], r.bin)
		out, code := r.zpctl("upgrade")
		switch {
		case code == 0 && strings.Contains(out, "upgraded:"):
			upgrades++
		case strings.Contains(out, "not possible right now"):
			postponed++
		default:
			close(stop)
			<-killerDone
			t.Fatalf("upgrade %d: exit %d: %s\noutput:\n%s", upgrades+1, code, out, r.out.String())
		}
		if !r.alive() {
			close(stop)
			<-killerDone
			t.Fatalf("zpinit died after %d upgrades; output:\n%s", upgrades, r.out.String())
		}
	}
	close(stop)
	<-killerDone
	if upgrades < want {
		t.Fatalf("only %d of %d upgrades went through (%d postponed)", upgrades, want, postponed)
	}
	t.Logf("%d upgrades, %d postponed", upgrades, postponed)

	r.waitState("churn", "RUNNING")
	time.Sleep(300 * time.Millisecond)
	churn := r.pid("churn")
	if got := pidsWithArg(tag); len(got) != 1 || got[0] != churn {
		t.Errorf("churn processes %v, want exactly the one zpinit knows (%d)", got, churn)
	}
	if got := r.pid("steady"); got != steady || !processAlive(steady) {
		t.Errorf("steady has PID %d, was %d", got, steady)
	}
	// Nothing left unreaped under zpinit.
	if z := zombieChildren(r.zp.Process.Pid); len(z) > 0 {
		t.Errorf("zombie children of zpinit: %v", z)
	}
}

// zombieChildren lists the zombie children of parent.
func zombieChildren(parent int) []int {
	entries, _ := os.ReadDir("/proc")
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		s := string(b)
		f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if len(f) >= 2 && f[0] == "Z" && f[1] == strconv.Itoa(parent) {
			out = append(out, pid)
		}
	}
	return out
}

// The new image is exec'd with the old one's command line. A binary
// that no longer knows one of those flags exits on it before any of its
// own code can react, which for PID 1 ends the container. The
// pre-flight check is given the command line and turns the binary down.
func TestUpgradeRefusesBinaryThatRejectsTheCommandLine(t *testing.T) {
	v1 := upgradeBin(t, "v1", "", false)
	retired := upgradeBin(t, "v2-flag-retired", "drop-flag", false)
	r := startUpgradeRig(t, v1, map[string]string{"services/10_a.toml": upgradeSleeper}, "--skip-entrypoint")
	r.waitState("a", "RUNNING")
	pid := r.pid("a")

	installBin(t, retired, r.bin)
	out, code := r.zpctl("upgrade")
	if code != 1 || !strings.Contains(out, "pre-flight check") || !strings.Contains(out, "does not accept the command line") ||
		!strings.Contains(out, "skip-entrypoint") {
		t.Fatalf("upgrade to a binary without the flag: exit %d: %s\noutput:\n%s", code, out, r.out.String())
	}
	if !r.alive() {
		t.Fatalf("zpinit died; output:\n%s", r.out.String())
	}
	if got := r.pid("a"); got != pid || !processAlive(pid) {
		t.Errorf("a has PID %d, was %d", got, pid)
	}
}

// The net under that check. An outgoing image that does not tell the
// pre-flight check its command line (any release before the check
// learned to ask) lets such a binary through, and the takeover then
// hits the unknown flag for real. It must roll back, not exit.
func TestUpgradeRollsBackOnRejectedCommandLine(t *testing.T) {
	v1 := upgradeBin(t, "v1-silent", "state-no-args", false)
	retired := upgradeBin(t, "v2-flag-retired", "drop-flag", false)
	r := startUpgradeRig(t, v1, map[string]string{"services/10_a.toml": upgradeSleeper}, "--skip-entrypoint")
	r.waitState("a", "RUNNING")
	pid := r.pid("a")

	installBin(t, retired, r.bin)
	out, code := r.zpctl("upgrade")
	if code != 1 || !strings.Contains(out, "rolled back") || !strings.Contains(out, "command line") {
		t.Fatalf("upgrade: exit %d: %s\noutput:\n%s", code, out, r.out.String())
	}
	if !r.alive() {
		t.Fatalf("zpinit died on the flag it does not know; output:\n%s", r.out.String())
	}
	if got := r.pid("a"); got != pid || !processAlive(pid) {
		t.Errorf("a has PID %d after the rollback, was %d", got, pid)
	}
	if out, code := r.zpctl("status"); code != 0 || stateOfRow(out, "a") != "RUNNING" {
		t.Errorf("status after the rollback: exit %d: %s", code, out)
	}
}

// A stop request is acted on while the new binary is being checked,
// even one that never answers: the check runs on the loop that handles
// stops, and its own timeout is longer than a runtime's grace period.
func TestUpgradeStopDuringHungPreflight(t *testing.T) {
	v1 := upgradeBin(t, "v1", "", false)
	r := startUpgradeRig(t, v1, map[string]string{"services/10_a.toml": upgradeSleeper})
	r.waitState("a", "RUNNING")
	pid := r.pid("a")

	hung := helperBin(t, "hung", "import \"time\"\n\nfunc main() { time.Sleep(2 * time.Minute) }\n")
	installBin(t, hung, r.bin)

	upgradeDone := make(chan string, 1)
	go func() {
		out, _ := r.zpctl("upgrade")
		upgradeDone <- out
	}()
	time.Sleep(500 * time.Millisecond) // the check is under way
	start := time.Now()
	_ = r.zp.Process.Signal(syscall.SIGTERM)
	select {
	case <-r.exited:
	case <-time.After(8 * time.Second):
		t.Fatalf("zpinit did not stop while the pre-flight check hung; output:\n%s", r.out.String())
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Errorf("the stop took %v; it waited for the check", el)
	}
	if c := r.zp.ProcessState.ExitCode(); c != 0 {
		t.Errorf("zpinit exit code %d, want 0", c)
	}
	if processAlive(pid) {
		t.Errorf("a (PID %d) survived the shutdown", pid)
	}
	select {
	case out := <-upgradeDone:
		if !strings.Contains(out, "shutting down") {
			t.Errorf("upgrade answered %q, want the shutdown refusal", out)
		}
	case <-time.After(5 * time.Second):
		t.Error("zpctl upgrade never returned")
	}
}

// As PID 1 of a container, with ordinary service files: nothing opts
// out of anything, and the upgrade must not cost a single process.
func TestUpgradeAsPID1(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("docker PID 1 test is Linux-only")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not on PATH")
	}
	if out, err := exec.Command("docker", "info").CombinedOutput(); err != nil {
		t.Skipf("docker daemon unavailable: %v\n%s", err, out)
	}
	v1, v2 := upgradeBin(t, "v1", "", true), upgradeBin(t, "v2", "", true)
	bad := upgradeBin(t, "v3-broken", "takeover-error", true)
	zpctlStatic := filepath.Join(t.TempDir(), "zpctl")
	build := exec.Command("go", "build", "-o", zpctlStatic, "../../cmd/zpctl")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build zpctl: %v\n%s", err, out)
	}

	cfg := t.TempDir()
	// Several services, so their spawns are spread over zpinit's
	// threads: the parent-death signal belongs to the spawning thread,
	// and the exec ends all threads but one.
	for i := 0; i < 6; i++ {
		writeFile(t, filepath.Join(cfg, "services", fmt.Sprintf("%d0_s%d.toml", i+1, i)), `
command = ["sleep", "300"]
restart = "always"
stop_timeout = "3s"
`)
	}

	name := fmt.Sprintf("zpinit-it-upgrade-%d-%d", os.Getpid(), time.Now().UnixNano())
	docker := func(args ...string) (string, error) {
		out, err := exec.Command("docker", args...).CombinedOutput()
		return string(out), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := docker(args...)
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	t.Cleanup(func() { _, _ = docker("rm", "-f", name) })

	// Copied in, not bind-mounted: the binary has to be replaceable
	// from inside, and `docker cp` works whether or not the daemon
	// shares this filesystem.
	must("create", "--name", name, "alpine:3.20", "zpinit")
	must("cp", v1, name+":/usr/local/bin/zpinit")
	must("cp", zpctlStatic, name+":/usr/local/bin/zpctl")
	must("cp", cfg+"/.", name+":/etc/zpinit")
	must("start", name)
	logs := func() string { out, _ := docker("logs", name); return out }

	pidsOf := func() string {
		t.Helper()
		var out string
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			out, _ = docker("exec", name, "zpctl", "status")
			if strings.Count(out, "RUNNING") == 6 {
				var pids []string
				for i := 0; i < 6; i++ {
					p, err := docker("exec", name, "zpctl", "pid", fmt.Sprintf("s%d", i))
					if err != nil {
						t.Fatalf("zpctl pid s%d: %v\n%s", i, err, p)
					}
					pids = append(pids, strings.TrimSpace(p))
				}
				return strings.Join(pids, " ")
			}
		}
		t.Fatalf("not all services RUNNING:\n%s\nlogs:\n%s", out, logs())
		return ""
	}
	before := pidsOf()
	replace := func(bin string) {
		t.Helper()
		must("cp", bin, name+":/usr/local/bin/zpinit.new")
		must("exec", name, "mv", "/usr/local/bin/zpinit.new", "/usr/local/bin/zpinit")
	}

	// Upgrade.
	replace(v2)
	out, err := docker("exec", name, "zpctl", "upgrade")
	if err != nil || !strings.Contains(out, "upgraded: zpinit v1 -> v2") {
		t.Fatalf("upgrade: %v\n%s\nlogs:\n%s", err, out, logs())
	}
	if after := pidsOf(); after != before {
		t.Errorf("service PIDs changed across the upgrade:\nbefore %s\nafter  %s\nlogs:\n%s", before, after, logs())
	}
	if out := must("exec", name, "cat", "/proc/1/comm"); strings.TrimSpace(out) != "zpinit" {
		t.Errorf("/proc/1/comm = %q after the upgrade, want zpinit", strings.TrimSpace(out))
	}
	if out := must("exec", name, "readlink", "/proc/1/exe"); strings.TrimSpace(out) != "/usr/local/bin/zpinit" {
		t.Errorf("/proc/1/exe = %q, want the new binary", strings.TrimSpace(out))
	}
	if out := must("inspect", "-f", "{{.State.Running}} {{.RestartCount}}", name); strings.TrimSpace(out) != "true 0" {
		t.Errorf("container state after the upgrade: %s", out)
	}

	// A broken binary: rolled back, still PID 1, nothing lost.
	replace(bad)
	out, err = docker("exec", name, "zpctl", "upgrade")
	if err == nil || !strings.Contains(out, "rolled back") {
		t.Fatalf("upgrade to a broken binary: %v\n%s\nlogs:\n%s", err, out, logs())
	}
	if after := pidsOf(); after != before {
		t.Errorf("service PIDs changed across the rollback:\nbefore %s\nafter  %s", before, after)
	}

	// The container still stops cleanly: PID 1 handles SIGTERM again.
	start := time.Now()
	must("stop", "-t", "20", name)
	if el := time.Since(start); el > 12*time.Second {
		t.Errorf("docker stop took %v after the upgrade; the graceful stop should fit well inside 20s", el)
	}
	if out := must("inspect", "-f", "{{.State.ExitCode}}", name); strings.TrimSpace(out) != "0" {
		t.Errorf("container exit code = %s, want 0; logs:\n%s", strings.TrimSpace(out), logs())
	}
}

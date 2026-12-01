//go:build linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/ctlproto"
	"github.com/0ploy/zpinit/internal/handover"
	"github.com/0ploy/zpinit/internal/machine"
	"github.com/0ploy/zpinit/internal/reaper"
	"github.com/0ploy/zpinit/internal/resources"
	"github.com/0ploy/zpinit/internal/service"
	"github.com/0ploy/zpinit/internal/supervisor"
)

const (
	// upgradeCheckTimeout bounds the pre-flight run of the new binary.
	upgradeCheckTimeout = 15 * time.Second
	// upgradeFreezeTimeout bounds how long the runners get to come to
	// rest. Reaping is off for this long at most when the upgrade is
	// then called off.
	upgradeFreezeTimeout = 3 * time.Second
)

// run carries out one upgrade request on the supervise loop. It
// returns only when the upgrade did not happen; when it does, execve
// replaces this process and the next image answers the client.
//
// Everything before the execve can fail without consequence: each step
// is undone and the old image carries on as if nobody had asked. The
// order is what makes that true, so it is spelled out:
//
//  1. Look at the binary. Same content as the one running: done.
//  2. Hold the supervisor still (Quiesce): no reload, no control verb,
//     no boot in flight, and none can start.
//  3. Check that the disk's configuration is the running one, and keep
//     its text: that text is what the next image is given.
//  4. Pre-flight: run the new binary, as an ordinary child, on a state
//     like the real one. It must read it and say so.
//  5. Stop reaping, park every runner, pause spawning. From here the
//     set of children cannot change from our side, and a child that
//     dies stays a zombie for the next image to reap.
//  6. Write the final state and execve.
func (u *upgrader) run(ctx context.Context, req supervisor.UpgradeRequest) *ctlproto.Response {
	if u.machine {
		return u.refused("not supported in machine mode")
	}
	if u.latch.requested.Load() {
		return u.refused("zpinit is shutting down")
	}

	// 1. The binary.
	path := req.Path
	if path == "" {
		p, err := os.Executable()
		if err != nil {
			return u.refused("cannot tell where zpinit was started from (%v); name the binary: zpctl upgrade PATH", err)
		}
		path = p
	}
	if !filepath.IsAbs(path) {
		return u.refused("%s is not an absolute path", path)
	}
	bin, err := os.Open(path)
	if err != nil {
		return u.refused("%v", err)
	}
	defer bin.Close()
	binInfo, err := bin.Stat()
	if err != nil {
		return u.refused("%v", err)
	}
	if !binInfo.Mode().IsRegular() || binInfo.Mode().Perm()&0o111 == 0 {
		return u.refused("%s is not an executable file", path)
	}
	newSum, err := sha256Of(bin)
	if err != nil {
		return u.refused("read %s: %v", path, err)
	}
	// The image that is running, by content rather than by path: the
	// path names the new file once the old one has been renamed over.
	// The same descriptor is the way back if the next image cannot take
	// over (see abortTakeover).
	self, err := os.Open("/proc/self/exe")
	if err != nil {
		return u.refused("cannot open the running binary: %v", err)
	}
	defer self.Close()
	oldSum, err := sha256Of(self)
	if err != nil {
		return u.refused("read the running binary: %v", err)
	}
	if newSum == oldSum {
		return &ctlproto.Response{Code: ctlproto.CodeOK,
			Msg: fmt.Sprintf("zpinit %s is already running the binary at %s; nothing to do", version, path)}
	}

	// 2. Standstill, first half.
	q, err := u.orch.Quiesce()
	if err != nil {
		return u.notNow(err)
	}
	// 5. needs more than Release to undo; undo grows with it.
	undo := q.Release

	// 3. The configuration.
	src, err := config.ReadSource(u.configDir)
	if err != nil {
		undo()
		return u.refused("%v", err)
	}
	disk, err := config.LoadSource(u.configDir, src)
	if err != nil {
		undo()
		return u.refused("the configuration on disk does not load: %v", err)
	}
	if err := q.ConfigDrift(disk); err != nil {
		undo()
		return u.refused("%v. Apply it with `zpctl update` (or revert it), then upgrade", err)
	}
	state := &handover.State{
		FromVersion:   version,
		Args:          os.Args[1:],
		ConfigDir:     u.configDir,
		ControlSocket: u.socket,
		Config:        *src,
		ContainerEnv:  u.containerEnv,
		ScriptEnv:     u.scriptEnv,
		Runners:       q.Preview(),
	}

	if upgradeTestFault == "state-no-args" {
		state.Args = nil
	}

	// 4. Pre-flight.
	if err := u.preflight(ctx, bin, state); err != nil {
		undo()
		return u.refused("%s did not pass the pre-flight check: %v", path, err)
	}

	// 5. Standstill, second half.
	if u.latch.requested.Load() {
		undo()
		return u.refused("zpinit is shutting down")
	}
	u.pauseReap()
	undo = func() {
		u.reaper.SetPaused(false)
		q.Release()
		u.resumeReap()
	}
	recs, err := q.FreezeRunners(upgradeFreezeTimeout)
	if err != nil {
		undo()
		return u.notNow(err)
	}
	owned := map[int]bool{}
	var doomed []string
	for _, rec := range recs {
		if rec.PID > 0 {
			owned[rec.PID] = true
			if rec.Pdeathsig {
				doomed = append(doomed, rec.Name)
			}
		}
	}
	if len(doomed) > 0 {
		// Only when zpinit is not PID 1 (a PID 1 never arms it). The
		// kernel would SIGKILL these at the execve, which ends the
		// thread that spawned them.
		undo()
		return u.refused("%s would be killed by the upgrade: zpinit is not PID 1 here, so services carry the parent-death signal. Set `pdeathsig = false` on them and restart them once",
			strings.Join(doomed, ", "))
	}
	u.reaper.SetPaused(true)
	for _, pid := range u.reaper.Tracked() {
		if !owned[pid] {
			// A reload_command, a readiness probe: nobody would be
			// waiting for it on the other side.
			undo()
			return u.notNow(fmt.Errorf("%w: a helper process (reload command or readiness probe, pid %d) is still running", supervisor.ErrBusy, pid))
		}
	}

	// 6. The switch.
	state.Runners = recs
	blob, err := state.Marshal()
	if err != nil {
		undo()
		return u.refused("encode the upgrade state: %v", err)
	}
	stateFile, err := handover.NewBlob(blob, filepath.Dir(u.socket))
	if err != nil {
		undo()
		return u.refused("%v", err)
	}
	// The file that is exec'd is named by path (so the process is still
	// called zpinit afterwards, not after a descriptor number); make
	// sure the path still names the file that was checked.
	if cur, err := os.Stat(path); err != nil || !os.SameFile(cur, binInfo) {
		stateFile.Close()
		undo()
		return u.refused("%s was replaced while it was being checked; run the upgrade again", path)
	}
	// Descriptor numbers are taken with RawFD, never with Fd: Fd would
	// switch the reply connection and the listening socket to blocking
	// mode, which they keep if the upgrade is called off below.
	fds := handover.NoFDs()
	fds.Lock = instanceLockFD
	if fds.State, err = handover.RawFD(stateFile); err == nil {
		fds.Rollback, err = handover.RawFD(self)
	}
	if err != nil {
		stateFile.Close()
		undo()
		return u.refused("%v", err)
	}
	if req.Reply != nil {
		if n, err := handover.RawFD(req.Reply); err == nil {
			fds.Reply = n
		}
	}
	// The listening socket goes along, so the next image has nothing to
	// bind. Without one (no socket could be bound here) it binds its own.
	if listener, err := u.listenerFile(); err == nil {
		defer listener.Close()
		if n, err := handover.RawFD(listener); err == nil {
			fds.Listener = n
		}
	}
	env := upgradeEnviron(os.Environ(), fds, "")
	u.log.Info("upgrade: switching to the new binary",
		"from", version, "binary", path, "sha256", newSum, "instances", len(recs))
	for _, fd := range fds.All() {
		_ = handover.SetCloexec(fd, false)
	}
	// Last look at the stop latch, as late as it can be (the same move
	// as execCmd's): a stop this image has caught would be forgotten by
	// the next one, which starts with an empty latch.
	if u.latch.requested.Load() {
		for _, fd := range fds.All() {
			_ = handover.SetCloexec(fd, true)
		}
		stateFile.Close()
		undo()
		return u.refused("zpinit is shutting down")
	}
	err = execve(path, os.Args, env)

	// Still here: the kernel refused the exec and nothing has changed.
	for _, fd := range fds.All() {
		_ = handover.SetCloexec(fd, true)
	}
	stateFile.Close()
	undo()
	return u.refused("exec %s: %v", path, err)
}

// notNow answers an upgrade that could not start because something was
// in flight. Not a refusal of the binary: the same request works a
// moment later.
func (u *upgrader) notNow(err error) *ctlproto.Response {
	reason := strings.TrimPrefix(err.Error(), supervisor.ErrBusy.Error()+": ")
	if !errors.Is(err, supervisor.ErrBusy) {
		return u.refused("%s", reason)
	}
	u.log.Info("upgrade postponed", "reason", reason)
	return &ctlproto.Response{Code: ctlproto.CodeFailed, Msg: "upgrade not possible right now: " + reason + "; nothing was changed, try again"}
}

// preflight runs `<new binary> --upgrade-check` on the state and
// requires the answer of a zpinit that can take over from it.
//
// The child is started through the reaper like every other child (no
// cmd.Wait next to the central wait4) and talks through plain files,
// not pipes: stdin is the state, stdout and stderr are anonymous files
// read back after it has exited. It is exec'd by descriptor, so what
// is checked is the file that was hashed even if the path is replaced
// meanwhile.
func (u *upgrader) preflight(ctx context.Context, bin *os.File, state *handover.State) error {
	blob, err := state.Marshal()
	if err != nil {
		return err
	}
	dir := filepath.Dir(u.socket)
	in, err := handover.NewBlob(blob, dir)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := handover.NewBlob(nil, dir)
	if err != nil {
		return err
	}
	defer out.Close()
	errOut, err := handover.NewBlob(nil, dir)
	if err != nil {
		return err
	}
	defer errOut.Close()

	cmd := exec.Command("/proc/self/fd/"+strconv.Itoa(int(bin.Fd())), "--upgrade-check")
	cmd.Args[0] = "zpinit"
	cmd.Env = upgradeCheckEnviron(os.Environ())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, errOut
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	proc, exitCh, err := u.reaper.SpawnTracked(func() (*os.Process, error) {
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return cmd.Process, nil
	})
	if err != nil {
		return fmt.Errorf("it could not be started: %w", err)
	}

	timer := time.NewTimer(upgradeCheckTimeout)
	defer timer.Stop()
	var info reaper.ExitInfo
	select {
	case info = <-exitCh:
	case <-timer.C:
		killCheck(proc.Pid, exitCh)
		return fmt.Errorf("no answer within %s", upgradeCheckTimeout)
	case <-u.latch.Done():
		// This runs on the supervise loop, which is also what acts on a
		// stop. A new binary that hangs must not hold a stop up for the
		// rest of its timeout: that is longer than a runtime's default
		// grace period.
		killCheck(proc.Pid, exitCh)
		return errors.New("zpinit is shutting down")
	case <-ctx.Done():
		killCheck(proc.Pid, exitCh)
		return ctx.Err()
	}
	if info.Signaled || info.ExitCode != 0 {
		why := firstLine(readBlob(errOut, 4096))
		if why == "" {
			why = "no message"
		}
		if info.Signaled {
			return fmt.Errorf("killed by %s: %s", info.Signal, why)
		}
		return fmt.Errorf("exit status %d: %s", info.ExitCode, why)
	}
	if !checkAnswerOK(readBlob(out, 4096)) {
		return errors.New("it is not a zpinit that can take over from this one (no valid answer to --upgrade-check)")
	}
	return nil
}

// upgradeCheckEnviron is the environment of the pre-flight child:
// zpinit's own, without the handover variables (never set here, but a
// check must not mistake itself for a takeover).
func upgradeCheckEnviron(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		if strings.HasPrefix(e, handover.EnvFDs+"=") || strings.HasPrefix(e, handover.EnvRollback+"=") {
			continue
		}
		out = append(out, e)
	}
	return out
}

// killCheck ends an overdue pre-flight child and waits, bounded, for
// its reap. An exit already in the channel means it is reaped and its
// PID may be reused: then nothing is signalled.
func killCheck(pid int, exitCh <-chan reaper.ExitInfo) {
	select {
	case <-exitCh:
		return
	default:
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-exitCh:
	case <-time.After(5 * time.Second):
	}
}

// readBlob returns up to max bytes from the start of f.
func readBlob(f *os.File, max int) string {
	buf := make([]byte, max)
	n, _ := f.ReadAt(buf, 0)
	return string(buf[:n])
}

func sha256Of(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, 1<<62)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// takeoverFromEnv reports whether this process is the incoming image
// of an in-place upgrade, and with which descriptors. The handover
// variables are removed from the environment either way, and the
// descriptors made close-on-exec, before anything else can start a
// child.
//
// The variables alone do not make a takeover: a container started with
// one of them set by hand has no such descriptor, and must boot
// normally rather than come up believing it has services to adopt.
func takeoverFromEnv(log func(msg string, args ...any)) (fds handover.FDs, rolledBack string, ok bool) {
	v, present := os.LookupEnv(handover.EnvFDs)
	rolledBack = os.Getenv(handover.EnvRollback)
	os.Unsetenv(handover.EnvFDs)
	os.Unsetenv(handover.EnvRollback)
	if !present {
		return handover.NoFDs(), "", false
	}
	fds, err := handover.ParseFDs(v)
	if err != nil {
		log("ignoring "+handover.EnvFDs+"; booting normally", "err", err)
		return handover.NoFDs(), "", false
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fds.State, &st); err != nil {
		log("ignoring "+handover.EnvFDs+": no such descriptor; booting normally", "fd", fds.State, "err", err)
		return handover.NoFDs(), "", false
	}
	// A state is always a regular file (a memfd or an unlinked
	// temporary). Whatever else sits at that number is a descriptor
	// this process happened to inherit, not a handover.
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		log("ignoring "+handover.EnvFDs+": the state descriptor is not a file; booting normally", "fd", fds.State)
		return handover.NoFDs(), "", false
	}
	for _, fd := range fds.All() {
		_ = handover.SetCloexec(fd, true)
	}
	return fds, rolledBack, true
}

// takeover is a prepared takeover: everything runSupervise needs, with
// nothing done yet that the previous image could not still undo by
// being exec'd back.
type takeover struct {
	cfg          *config.Config
	reaper       *reaper.Reaper
	bootEnv      map[string]string
	containerEnv map[string]string
	scriptEnv    map[string]string
	resourceEnv  map[string]string
	snap         resources.Snapshot
	info         *resumeInfo
}

// runTakeover is the incoming image's entry point: it carries on
// supervising from the state the previous image left, in place of
// run's boot.
//
// It has two halves with different rules. prepareTakeover may fail, and
// then the previous image is exec'd back (abortTakeover): nothing has
// been reaped, signalled or started, so that image finds the world as
// it left it. From runSupervise on there is no way back (its first act
// is to start reaping) and nothing is allowed to be fatal.
func runTakeover(log *slog.Logger, opts runOpts, fds handover.FDs, rolledBack string) machine.Outcome {
	t, err := prepareTakeover(log, fds, rolledBack)
	if err != nil {
		return abortTakeover(log, opts.latch, fds, rolledBack, err)
	}
	adoptInstanceLock(fds.Lock)
	if os.Getenv("ZPINIT_NO_BANNER") != "1" {
		fmt.Fprintf(os.Stderr, "[zpinit %s] context=container mode=supervise takeover-from=%s instances=%d\n",
			version, t.info.state.FromVersion, len(t.info.state.Runners))
	}
	opts.resume = t.info
	return runSupervise(log, t.cfg.Dir, t.cfg, t.bootEnv, t.containerEnv, t.scriptEnv, t.resourceEnv, t.snap, t.reaper, opts)
}

// prepareTakeover reads the state and builds everything from it. A
// panic counts as a failure: a bug here must end in a rollback, not in
// a dead PID 1.
func prepareTakeover(log *slog.Logger, fds handover.FDs, rolledBack string) (t *takeover, err error) {
	defer func() {
		if p := recover(); p != nil {
			t, err = nil, fmt.Errorf("panic during takeover: %v", p)
		}
	}()
	switch {
	case upgradeTestFault == "takeover-error" && rolledBack == "":
		return nil, errors.New("injected takeover failure")
	case upgradeTestFault == "takeover-panic" && rolledBack == "":
		panic("injected takeover panic")
	case upgradeTestFault == "rollback-error" && rolledBack != "":
		return nil, errors.New("injected rollback failure")
	}

	blob, err := handover.ReadFD(fds.State)
	if err != nil {
		return nil, err
	}
	plan, err := planResume(blob)
	if err != nil {
		return nil, err
	}
	st, cfg := plan.state, plan.cfg
	for _, w := range cfg.Warnings {
		log.Warn("config", "warning", w)
	}

	// The env layers, rebuilt the way run composes them at boot, with
	// entrypoint.d's part taken from the state instead of from running
	// the scripts.
	containerEnv := nonNilEnv(st.ContainerEnv)
	scriptEnv := nonNilEnv(st.ScriptEnv)
	finalEnv := layeredMerge(cfg.Globals.Env, containerEnv, scriptEnv)
	snap := resources.Detect().WithReserves(
		cfg.Globals.Resources.ReserveCPU,
		cfg.Globals.Resources.ReserveMemory.Bytes(),
	)
	resourceEnv := snap.EnvVars()
	// For an auto service nobody handed over; the handed-over ones get
	// their size from the instances that exist.
	cfg.Services = supervisor.ResolveAutoReplicasAtBoot(cfg.Services, snap)

	// Register every inherited child with the reaper now. The reap loop
	// does not exist yet, so a child that died during the switch is
	// still a zombie and its exit reaches its runner like any other.
	r := reaper.New(log)
	procs := map[supervisor.InstanceKey]supervisor.Process{}
	for _, rec := range st.Runners {
		if rec.PID <= 0 {
			continue
		}
		key := supervisor.InstanceKey{File: rec.File, Index: rec.Index}
		if _, dup := procs[key]; dup {
			continue
		}
		procs[key] = supervisor.WrapServiceProcess(service.Adopt(rec.Name, rec.PID, rec.UpSince, r))
	}

	return &takeover{
		cfg:          cfg,
		reaper:       r,
		bootEnv:      layeredMerge(finalEnv, resourceEnv),
		containerEnv: containerEnv,
		scriptEnv:    scriptEnv,
		resourceEnv:  resourceEnv,
		snap:         snap,
		info:         &resumeInfo{state: st, fds: fds, procs: procs, rolledBack: rolledBack},
	}, nil
}

func nonNilEnv(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// abortTakeover is what happens when this image cannot take over: exec
// the previous image back, with the same state, and let it carry on.
// It can, because it wrote that state and nothing has changed since.
//
// One rollback only. If this image IS the previous one and still cannot
// take over, or there is nothing to exec, zpinit stays alive as a bare
// init (runDegraded). Exiting would end PID 1 and with it every
// service, which is the one outcome an upgrade must never have.
func abortTakeover(log *slog.Logger, latch *stopLatch, fds handover.FDs, rolledBack string, cause error) machine.Outcome {
	log.Error("could not take over from the previous zpinit", "err", cause)
	reason := cause.Error()
	if rolledBack == "" && fds.Rollback >= 0 {
		log.Warn("rolling back: exec'ing the previous zpinit")
		env := upgradeEnviron(os.Environ(), fds, reason)
		for _, fd := range fds.All() {
			_ = handover.SetCloexec(fd, false)
		}
		// By descriptor: the path now names this binary. The process is
		// called after the descriptor number from here on (`ps` shows
		// "7", not "zpinit") until the next upgrade or restart.
		err := execve("/proc/self/fd/"+strconv.Itoa(fds.Rollback), os.Args, env)
		for _, fd := range fds.All() {
			_ = handover.SetCloexec(fd, true)
		}
		log.Error("rollback failed", "err", err)
		reason += "; rollback failed: " + err.Error()
	} else if rolledBack != "" {
		reason = "the upgrade failed (" + rolledBack + ") and the previous zpinit could not resume either: " + reason
	}
	return runDegraded(log, latch, fds, reason)
}

// runDegraded keeps PID 1 alive when neither image could take over.
// Nothing is supervised: the services run on, exits are reaped, and
// there is no control socket. On a stop signal every child is asked to
// terminate and zpinit exits; in a container the kernel then ends
// whatever is left.
func runDegraded(log *slog.Logger, latch *stopLatch, fds handover.FDs, reason string) machine.Outcome {
	log.Error("zpinit is running DEGRADED after a failed upgrade: services keep running but are not supervised (no restarts, no zpctl). Restart the container at the next opportunity.",
		"reason", reason)
	replyUpgrade(fds.Reply, &ctlproto.Response{
		Code: ctlproto.CodeFailed,
		Msg:  "upgrade FAILED and could not be rolled back; zpinit is alive but no longer supervising (services keep running, restart the container): " + oneLine(reason, 500),
	})
	// The listening socket is closed as well: nobody will serve it, and
	// a zpctl that is refused learns more than one that hangs.
	for _, fd := range []int{fds.State, fds.Rollback, fds.Listener} {
		if fd >= 0 {
			_ = syscall.Close(fd)
		}
	}
	adoptInstanceLock(fds.Lock)

	stopReap := startReapLoop(log, reaper.New(log))
	<-latch.Done()
	log.Info("stop requested; asking every child to terminate", "signal", latch.Signal())
	for _, pid := range childPIDs() {
		// Services are process-group leaders; the negative PID reaches
		// their forks too.
		if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && len(childPIDs()) > 0; {
		time.Sleep(100 * time.Millisecond)
	}
	stopReap()
	return machine.Outcome{Code: 1}
}

// childPIDs lists this process's direct children from /proc.
func childPIDs() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := strconv.Itoa(os.Getpid())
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
		// "pid (comm) state ppid ..."; comm may contain ')' itself.
		s := string(b)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		if f := strings.Fields(s[i+1:]); len(f) >= 2 && f[1] == self && f[0] != "Z" {
			out = append(out, pid)
		}
	}
	return out
}

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/logrotate"
	"github.com/0ploy/zpinit/internal/reaper"
	"github.com/0ploy/zpinit/internal/resources"
	"github.com/0ploy/zpinit/internal/service"
)

// reapGrace is the slack added on top of each service's stop_timeout
// to cover SIGKILL → kernel kill → SIGCHLD → reaper dispatch. Used
// both for per-service stop budgets in stopAll and for the
// orchestrator-wide ShutdownBudget calculation, so the supervisor
// outer wait can never trip before stopAll's inner wait.
const reapGrace = 5 * time.Second

// shutdownHeadroom is the constant slop above sum-of-(stop_timeout +
// reapGrace) that ShutdownBudget reports — covers exit-code
// computation and final reap-drain on the way out.
const shutdownHeadroom = 30 * time.Second

// Orchestrator owns the multi-service lifecycle: ordered boot with
// readiness probes, optional shutdown trigger from a single watched
// service, and reverse-order teardown. Per-service state machines and
// restart logic live in Runner; this is just the cross-service
// orchestration on top.
type Orchestrator struct {
	baseEnv []string
	// baseEnvBuilder, if set, is invoked to recompute baseEnv. main.go
	// installs this so SIGHUP can propagate globals.Env changes to
	// restarted services without re-running entrypoint.d, and so the
	// watcher-driven resource updates can refresh ZPINIT_CPU_COUNT
	// and friends without rerunning scripts either. nil means
	// baseEnv is fixed at construction (the default for tests).
	baseEnvBuilder func(globalsEnv, resourceEnv map[string]string) []string
	// configCommitHook, if set, is invoked after every reload commits a
	// new config, carrying whether the new service set needs the live
	// resource watcher. main.go installs it so a reload that introduces
	// the first `replicas = "auto"` / `reload_on_change` service starts
	// the watcher that boot deliberately skipped. Read and written under
	// o.mu; the callback itself runs outside the lock.
	configCommitHook func(needsResourceWatch bool)
	// resourceEnv is the latest set of detected resource env vars
	// (ZPINIT_CPU_COUNT/CPU_QUOTA/MEMORY_BYTES). Updated by
	// OnResourceChange when the watcher commits a delta; passed
	// into baseEnvBuilder on every recompose.
	resourceEnv map[string]string
	// currentSnapshot mirrors the Watcher's last committed
	// Snapshot. Reload uses it to resolve `replicas = "auto"` in
	// freshly-loaded configs so the diff machinery sees the
	// scaled count rather than the disk-loaded 0.
	currentSnapshot resources.Snapshot
	log             *slog.Logger

	// Dependency hooks — fields rather than constructor args so tests
	// in the same package can swap them after NewOrchestrator without
	// having to thread them through. Production wires real
	// service.Spawn / defaultProber / RealClock.
	spawner Spawner
	oneShot OneShotSpawner
	prober  Prober
	clock   Clock

	// reloadMu serializes Reload-vs-Reload (e.g. SIGHUP racing with
	// `zpctl update`). Held for the synchronous duration of a reload
	// (slice mutations and watcher rebind); does NOT cover the async
	// boot of newly-added services.
	reloadMu sync.Mutex

	// reloadBootMu serializes the detached boot phase across
	// back-to-back reloads. Without this, reload N's runReloadBoots
	// could interleave with reload N+1's adds — losing the
	// filename-order invariant that initial boot relies on (a later
	// service must not start while an earlier one is still booting).
	// Separate from reloadMu so the diff phase of N+1 doesn't have
	// to wait for the boot phase of N (which can be many seconds).
	reloadBootMu sync.Mutex

	// mu protects runners and cfg. Reload takes a write lock around
	// each slice mutation; readers (status/findRunner/exitCode) take a
	// read lock and either iterate while held or copy out under it.
	mu      sync.RWMutex
	cfg     *config.Config
	runners []*Runner

	// runnerCtx and wg are populated by Run and used by spawnRunnerGoroutine.
	// Each Runner derives its own cancel-able sub-context so removeServiceGroup
	// can terminate its goroutine without waiting for orchestrator shutdown.
	runnerCtx context.Context
	wg        *sync.WaitGroup

	// earlyShutdownCh is closed by the exit_code_from watcher when the
	// watched service reaches a terminal state. Run() selects on it
	// alongside ctx.Done. Created in Run; never reset (closing is
	// one-shot via shutdownOnce).
	earlyShutdownCh chan struct{}
	shutdownOnce    sync.Once
	// watcherCancel cancels the currently-active watcher goroutine, if
	// any. Reload calls this before installing a new watcher so a
	// retargeted exit_code_from doesn't fire shutdown for a stale
	// target. Mutated only under mu.
	watcherCancel context.CancelFunc
	// watcherGen identifies the current watcher installation. Each
	// installExitCodeWatcher invocation bumps it; spawned goroutines
	// capture the value at spawn time and re-check it under mu before
	// firing shutdown. Without this, the old watcher could observe
	// its target reach terminal state between WaitTerminal returning
	// and watcherCancel being called by a retarget, and would then
	// fire shutdown for a service the new config no longer cares about.
	watcherGen uint64
	// stopping is set (under mu) at the top of stopAll and reset by
	// the next Run. Once teardown has begun, every path that could
	// register or (re)start a runner must refuse: a reload boot,
	// autoscale commit, or `zpctl start` landing during stopAll would
	// otherwise spawn a child after its group was already stopped.
	// Nobody signals that child again; it dies by Pdeathsig SIGKILL
	// when PID 1 exits, skipping graceful stop entirely.
	stopping bool

	// opMu guards the op gate an in-place upgrade closes (handover.go):
	// ops counts state-changing operations in flight, quiesced refuses
	// new ones. A leaf lock: nothing else is taken while it is held.
	opMu     sync.Mutex
	ops      int
	quiesced bool

	// takeover, set by SetTakeover and consumed by the next Run, makes
	// that Run carry on from a previous image's instances instead of
	// booting. resumed stays true for the life of such a Run; the
	// counters and takeoverDone report what it did. All under mu.
	takeover         *Takeover
	takeoverDone     chan struct{}
	takeoverRestored int
	takeoverStarted  int
	resumed          bool
}

// errShuttingDown is returned by mutating entry points (Reload,
// registerAndBoot, control start/restart) once stopAll has begun.
var errShuttingDown = errors.New("supervisor is shutting down")

// errNotRunning is returned by registerAndBoot before Orchestrator.Run
// has published runnerCtx and wg. The window is real in production:
// runSupervise starts the control socket BEFORE orch.Run, so a `zpctl
// update` that lands in between reaches the reload path against a
// half-built orchestrator. Registering there used to panic outright
// ("cannot create context from nil parent"), recovered by the control
// handler but leaving the reload half-applied.
var errNotRunning = errors.New("supervisor is not running yet")

// isStopping reports whether stopAll has begun teardown.
func (o *Orchestrator) isStopping() bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.stopping
}

// recoverLog is a deferred panic backstop for goroutines spawned by
// the control/reload/scale paths. A panic in any goroutine kills the
// whole process; in PID 1 that takes the container down, so fanout
// goroutines log and drop their work instead. Mirrors safeReap in
// cmd/zpinit/initwrap.go.
func recoverLog(log *slog.Logger, where string) {
	if p := recover(); p != nil {
		log.Error("panic recovered; work dropped", "where", where, "panic", p)
	}
}

// SetBaseEnvBuilder installs a function that recomposes the
// per-service base env. Called by Reload (passes new globals.Env)
// and by OnResourceChange (passes new resourceEnv). Optional; if
// unset, both paths leave baseEnv unchanged.
func (o *Orchestrator) SetBaseEnvBuilder(fn func(globalsEnv, resourceEnv map[string]string) []string) {
	o.mu.Lock()
	o.baseEnvBuilder = fn
	o.mu.Unlock()
}

// SetConfigCommitHook installs a callback invoked after each reload
// commits a new config. Optional; unset means no notification (the
// default for tests). Same "main.go wires it after construction"
// pattern as SetBaseEnvBuilder.
func (o *Orchestrator) SetConfigCommitHook(fn func(needsResourceWatch bool)) {
	o.mu.Lock()
	o.configCommitHook = fn
	o.mu.Unlock()
}

// notifyConfigCommitted fires the commit hook against the config that
// was just committed. The predicate is evaluated under o.mu (Reload
// swaps o.cfg wholesale and the scaler writes Replicas.N under the same
// lock) but the callback runs after the unlock, so a hook that calls
// back into the orchestrator cannot deadlock.
func (o *Orchestrator) notifyConfigCommitted() {
	o.mu.RLock()
	fn := o.configCommitHook
	needs := fn != nil && o.cfg != nil && o.cfg.NeedsResourceWatch()
	o.mu.RUnlock()
	if fn == nil {
		return
	}
	fn(needs)
}

// SetCurrentSnapshot records the latest committed resource
// Snapshot. main.go calls this at boot with the seed snapshot and
// OnResourceChange updates it on every commit. Reload uses the
// value to resolve `replicas = "auto"` in newly-loaded configs.
func (o *Orchestrator) SetCurrentSnapshot(snap resources.Snapshot) {
	o.mu.Lock()
	o.currentSnapshot = snap
	o.mu.Unlock()
}

// CurrentSnapshot returns the resource Snapshot the orchestrator is
// acting on: the boot detection, or the last one OnResourceChange
// applied. The resource watcher starts from it and main.go's dispatch
// loop compares it with the watcher's latest commit, so the two can
// never drift apart unnoticed.
func (o *Orchestrator) CurrentSnapshot() resources.Snapshot {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.currentSnapshot
}

// SetResourceEnv records the current detected resource env vars,
// recomputes the orchestrator's baseEnv, and pushes the new slice
// into every live Runner. Each runner caches its own baseEnv at
// construction time and reads it on respawn; without the push, a
// fallback-restart triggered by a resource change would spawn the
// new child with stale env. Called once at boot from main.go and
// again from OnResourceChange.
func (o *Orchestrator) SetResourceEnv(env map[string]string) {
	o.mu.Lock()
	o.resourceEnv = env
	if o.baseEnvBuilder != nil && o.cfg != nil {
		o.baseEnv = o.baseEnvBuilder(o.cfg.Globals.Env, env)
	}
	newBaseEnv := o.baseEnv
	runners := append([]*Runner(nil), o.runners...)
	o.mu.Unlock()
	for _, r := range runners {
		r.SetBaseEnv(newBaseEnv)
	}
}

// NewOrchestrator builds an Orchestrator wired to the production
// spawner and prober (both backed by the given reaper).
func NewOrchestrator(cfg *config.Config, baseEnv []string, r *reaper.Reaper, log *slog.Logger) *Orchestrator {
	if log == nil {
		log = slog.Default()
	}
	return &Orchestrator{
		cfg:     cfg,
		baseEnv: baseEnv,
		log:     log,
		spawner: serviceSpawner(r, log),
		oneShot: serviceOneShotSpawner(r, log),
		prober:  defaultProber(r, log),
		clock:   RealClock(),
	}
}

func serviceSpawner(r *reaper.Reaper, log *slog.Logger) Spawner {
	return func(svc config.Service, env []string) (Process, error) {
		p, err := service.Spawn(svc, env, r, log)
		if err != nil {
			return nil, err
		}
		return WrapServiceProcess(p), nil
	}
}

func serviceOneShotSpawner(r *reaper.Reaper, log *slog.Logger) OneShotSpawner {
	return func(name string, svc config.Service, command, env []string) (<-chan reaper.ExitInfo, error) {
		_, ch, err := service.SpawnOneShot(name, svc, command, env, r, log)
		return ch, err
	}
}

// Run drives the supervisor: ordered boot, then steady-state until
// either ctx is canceled or the exit_code_from service reaches a
// terminal state. Returns the supervisor exit code.
func (o *Orchestrator) Run(ctx context.Context) int {
	// Each Runner needs its own goroutine. They all share runnerCtx,
	// which we cancel on the way out so they exit cleanly. Defer order
	// is load-bearing: wg.Wait must run AFTER cancelRunners, so we defer
	// wg.Wait first (runs last on return) and cancelRunners second (runs
	// first on return) — otherwise wg.Wait blocks forever while runners
	// are still parked in select.
	var wg sync.WaitGroup
	defer wg.Wait()
	runnerCtx, cancelRunners := context.WithCancel(context.Background())
	defer cancelRunners()

	// All setup writes go through o.mu so external readers (control
	// server's snapshotRunners, the eventual installExitCodeWatcher)
	// get a happens-before edge before they observe the orchestrator
	// running. Without the lock the writes here race with anything
	// that reads o.runners/o.runnerCtx — even though those readers
	// take RLock, the writer must publish via Lock to pair.
	o.mu.Lock()
	o.runners = nil
	takeover, takeoverDone := o.takeover, o.takeoverDone
	o.takeover = nil
	o.resumed = takeover != nil
	if takeover != nil {
		// In-place upgrade: carry on from the previous image's instances
		// (handover.go). Restored before any Run goroutine exists.
		o.runners = o.buildTakeoverRunnersLocked(takeover)
	} else {
		for _, svc := range o.cfg.Services {
			o.runners = append(o.runners, expandServiceToRunners(svc, o.baseEnv, o.spawner, o.clock, o.log)...)
		}
	}
	sortRunners(o.runners)
	o.runnerCtx = runnerCtx
	o.wg = &wg
	o.earlyShutdownCh = make(chan struct{})
	// Reset the once so a re-Run on the same Orchestrator (only tests
	// today) can still fire early-shutdown. Pairing the reset with the
	// fresh earlyShutdownCh keeps the two consistent.
	o.shutdownOnce = sync.Once{}
	o.stopping = false
	runnersSnap := append([]*Runner(nil), o.runners...)
	for _, r := range runnersSnap {
		r.setShuttingDown(false)
	}
	// Add inside the publishing critical section, matching the rule
	// every other registration path follows. Trivially safe here (the
	// deferred Wait cannot have started yet), but keeping the shape
	// uniform means there is exactly one Add discipline to reason about.
	wg.Add(len(runnersSnap))
	o.mu.Unlock()

	for _, r := range runnersSnap {
		o.spawnRunnerGoroutine(r, runnerCtx, &wg)
	}

	if takeover != nil {
		// Every handed-over instance has its runner and that runner is
		// live. Instances the previous image did not hand over (boot
		// skips the restored ones) are started below; boot never fails
		// a takeover.
		close(takeoverDone)
	}

	bootErr := o.boot(ctx)
	if errors.Is(bootErr, errBootInterrupted) {
		// A stop request that lands mid-boot is a shutdown, not a boot
		// failure: same teardown, same exit code as one that arrives
		// after boot. Returning 1 here made every `docker stop` during
		// a slow readiness probe look like a crashed container.
		o.log.Info("shutdown requested during boot; shutting down")
		o.stopAll()
		return o.exitCode()
	}
	if bootErr != nil {
		o.log.Error("boot failed", "err", bootErr)
		o.stopAll()
		return 1
	}
	if takeover != nil {
		restored, started := o.TakeoverCounts()
		o.log.Info("takeover complete", "restored", restored, "started", started)
		go o.reconcileAutoScale()
	} else {
		o.log.Info("boot complete", "services", len(runnersSnap))
	}

	// Optional: watch the configured exit_code_from service for terminal
	// state, which triggers an orderly shutdown of everything else.
	o.installExitCodeWatcher()

	select {
	case <-ctx.Done():
		o.log.Info("ctx canceled; shutting down")
	case <-o.earlyShutdownCh:
		o.log.Info("exit_code_from service ended; shutting down siblings")
	}

	o.stopAll()
	return o.exitCode()
}

// errBootInterrupted is boot's answer when the supervisor's ctx was
// canceled while services were still coming up. Run treats it as the
// start of a normal shutdown.
var errBootInterrupted = errors.New("boot interrupted by shutdown")

func (o *Orchestrator) boot(ctx context.Context) error {
	// Boot reads o.runners; held under read lock while we iterate so
	// concurrent Reload sees a consistent slice. Per-service work
	// (Start, WaitBootResult, probe) does not hold the lock — only the
	// iteration capture does. boot_timeout is applied per-service so a
	// slow first service can't eat the entire boot budget and starve
	// later services of their probe window. This matches reload-boot's
	// per-job timeout and the contract documented in CLAUDE.md.
	// reloadBootMu is held across the whole initial boot: the control
	// socket and SIGHUP are already live, so a reload can land mid-boot
	// and register adds whose detached runReloadBoots must queue behind
	// this loop. Without the lock those boots interleave with initial
	// boot and break the readiness-blocks-next-service ordering.
	o.reloadBootMu.Lock()
	defer o.reloadBootMu.Unlock()

	o.mu.RLock()
	snap := append([]*Runner(nil), o.runners...)
	bootTimeout := o.cfg.Globals.BootTimeout.Std()
	resumed := o.resumed
	o.mu.RUnlock()
	for _, r := range snap {
		// ctx is the supervisor's lifetime: once it is canceled a stop
		// was requested, so don't start the next service just to stop
		// it again.
		if ctx.Err() != nil {
			return errBootInterrupted
		}
		// Taken over from the previous image: already in the state it
		// was handed over in, not to be started again.
		if r.wasAdopted() {
			continue
		}
		bctx, bcancel := context.WithTimeout(ctx, bootTimeout)
		err := o.bootOne(bctx, r)
		bcancel()
		if err != nil {
			// Checked on the parent ctx, not bctx: an expired
			// boot_timeout is a real boot failure, a canceled parent is
			// a stop request. It comes before the on_boot_failure and
			// removed-by-reload branches because neither applies once
			// the supervisor is going down.
			if ctx.Err() != nil {
				return errBootInterrupted
			}
			// A reload that removed this service while boot was busy
			// with an earlier one leaves a stale pointer in snap; its
			// Run goroutine is gone, so bootOne fails. That is an
			// operator action, not a boot failure: failing here would
			// kill a healthy container over a legal config change.
			if !o.isRegistered(r) {
				o.log.Info("boot: service removed by reload during boot; skipping",
					"service", r.DisplayName())
				continue
			}
			// on_boot_failure = "continue": keep PID 1 alive so
			// operators can `docker exec` in and repair the image in
			// place. The service is left in whatever state it reached
			// (BACKOFF or FATAL under a restarting policy, STOPPED
			// otherwise) and stays visible in `zpctl status`; later
			// services still boot, because filename order is a start
			// order and not a hard dependency graph.
			if r.Cfg().OnBootFailure == config.BootContinue {
				o.log.Error("boot: service failed to boot; continuing (on_boot_failure = continue)",
					"service", r.DisplayName(), "err", err)
				continue
			}
			// After a takeover a boot failure is never fatal, whatever
			// on_boot_failure says: failing here stops every service the
			// upgrade just carried over and ends PID 1.
			if resumed {
				o.log.Error("takeover: service failed to start; the others keep running",
					"service", r.DisplayName(), "err", err)
				continue
			}
			return fmt.Errorf("%s: %w", r.DisplayName(), err)
		}
	}
	return nil
}

// isRegistered reports whether r (pointer identity) is still in the
// live runner set. A reload that removes or restarts a service
// deregisters the old runner; boot uses this to tell "removed by
// reload" apart from a real boot failure.
func (o *Orchestrator) isRegistered(r *Runner) bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	for _, cur := range o.runners {
		if cur == r {
			return true
		}
	}
	return false
}

// finishReadiness runs r's [ready] probe (if configured) and marks the
// runner ready per its on_timeout policy. Called once WaitBootResult has
// reported Running. Returns nil when the service counts as ready (no
// probe, probe passed, or on_timeout=continue) and a "readiness:"-wrapped
// error only when the probe failed under on_timeout=fail.
//
// Single home for the env-build + waitReady + MarkReady sequence shared
// by initial boot (bootOne), `start --wait` (WaitUntilReady), and
// reload-added services (bootReloadJob): the probe env MUST come through
// r.BaseEnv() (SetResourceEnv can fire mid-boot) and the on_timeout
// contract must not drift between the three call sites.
func (o *Orchestrator) finishReadiness(ctx context.Context, r *Runner) error {
	cfg := r.Cfg()
	if cfg.Ready == nil {
		// No probe: ready as soon as Running, so `zpctl ready` doesn't
		// have to special-case "no probe" everywhere.
		r.MarkReady()
		return nil
	}
	env := service.MergeEnv(r.BaseEnv(), cfg.Env)
	if err := waitReady(ctx, cfg, env, o.prober, o.log); err != nil {
		// A canceled ctx is a shutdown (or an abandoned wait), not a
		// probe that ran out its timeout: on_timeout = "continue" must
		// not turn it into "ready".
		if errors.Is(ctx.Err(), context.Canceled) {
			return fmt.Errorf("readiness: %w", ctx.Err())
		}
		if cfg.Ready.OnTimeout == config.ReadyContinue {
			// The operator opted into "best effort"; count it as ready so
			// boot / `zpctl ready` don't block forever on a probe the
			// service explicitly tolerates timing out.
			r.MarkReady()
			o.log.Warn("readiness failed; continuing per on_timeout", "service", r.DisplayName(), "err", err)
			return nil
		}
		return fmt.Errorf("readiness: %w", err)
	}
	r.MarkReady()
	return nil
}

func (o *Orchestrator) bootOne(ctx context.Context, r *Runner) error {
	cfg := r.Cfg()
	name := r.DisplayName()
	o.log.Info("boot: starting", "service", name)
	if err := r.StartCtx(ctx); err != nil {
		return fmt.Errorf("send start: %w", err)
	}

	if err := r.WaitBootResult(ctx); err != nil {
		// A one-off worker (restart = "never") can finish its whole
		// job before this wait even starts. That is completion, not a
		// boot failure; the readiness probe is skipped because there
		// is nothing left to probe.
		if r.CompletedCleanly() {
			r.MarkReady()
			o.log.Info("boot: service completed cleanly before boot check; counting as booted", "service", name)
			return nil
		}
		return fmt.Errorf("waiting for running: %w", err)
	}

	if err := o.finishReadiness(ctx, r); err != nil {
		return err
	}
	if cfg.Ready != nil {
		o.log.Info("boot: ready", "service", name)
	}
	return nil
}

// WaitUntilReady blocks until r is RUNNING and its [ready] probe has
// passed, or it reaches a terminal/FATAL state, or ctx expires. It is
// the wait half of `zpctl start --wait` / `restart --wait`: the caller
// has already issued StartCtx, and this mirrors bootOne's
// WaitBootResult → waitReady → MarkReady sequence so a manual start
// gets the same readiness semantics boot does (the [ready] probe is
// otherwise boot-time only). Reaching Running is bounded by the global
// boot_timeout; the probe is bounded by its own [ready].timeout.
// on_timeout=continue counts as ready, matching bootOne.
func (o *Orchestrator) WaitUntilReady(ctx context.Context, r *Runner) error {
	o.mu.RLock()
	bootTimeout := o.cfg.Globals.BootTimeout.Std()
	o.mu.RUnlock()

	bctx, bcancel := context.WithTimeout(ctx, bootTimeout)
	err := r.WaitBootResult(bctx)
	bcancel()
	if err != nil {
		// Same completion semantics as bootOne: a fast-finishing
		// one-off counts as up for `start --wait` purposes.
		if r.CompletedCleanly() {
			r.MarkReady()
			return nil
		}
		return err
	}

	return o.finishReadiness(ctx, r)
}

// installExitCodeWatcher (re)installs the watcher goroutine for the
// currently-configured exit_code_from service. Idempotent: any
// previously-running watcher is canceled first. Caller must NOT hold
// o.mu — this function takes the write lock to swap watcherCancel.
func (o *Orchestrator) installExitCodeWatcher() {
	o.mu.Lock()
	if o.watcherCancel != nil {
		o.watcherCancel()
		o.watcherCancel = nil
	}
	name := o.cfg.Globals.ExitCodeFrom
	if name == "default" {
		o.mu.Unlock()
		return
	}
	var target *Runner
	for _, r := range o.runners {
		if r.Cfg().Name == name {
			target = r
			break
		}
	}
	if target == nil {
		o.mu.Unlock()
		return
	}
	// runnerCtx is populated by Run before any reload can fire in
	// production, but defend against tests that call this directly so
	// a nil parent doesn't panic context.WithCancel.
	parent := o.runnerCtx
	if parent == nil {
		parent = context.Background()
	}
	wctx, wcancel := context.WithCancel(parent)
	o.watcherCancel = wcancel
	o.watcherGen++
	gen := o.watcherGen
	earlyCh := o.earlyShutdownCh
	once := &o.shutdownOnce
	o.mu.Unlock()

	go func() {
		for {
			state, err := target.WaitTerminal(wctx)
			if err != nil {
				// Watcher canceled (reload retarget or orchestrator shutdown);
				// don't fire early-shutdown.
				return
			}
			// Re-check under the lock that we're still the current
			// installation. A reload that retargets exit_code_from cancels
			// our wctx, but cancel does not synchronize with our progress:
			// if the old target reached terminal state at the same instant,
			// WaitTerminal can return nil here even though Reload has since
			// installed a new watcher for a different service. Firing
			// shutdown in that window would terminate the supervisor for
			// the wrong reason.
			o.mu.RLock()
			stillCurrent := o.watcherGen == gen
			o.mu.RUnlock()
			if !stillCurrent {
				return
			}
			// An operator Stop or Restart transits Stopped on its way;
			// that is the operator managing a service, not the service
			// this container exists for coming to an end, so it must
			// not take the container down. Park until the runner leaves
			// the terminal state (a Restart's start half, or a later
			// `zpctl start`) and keep watching: it can still end on its
			// own, or crash-loop to FATAL, afterwards. A target that is
			// stopped and left stopped parks here for good, which is
			// the point: the container outlives it.
			if info := target.LastTerminal(); info.Valid && info.Manual {
				o.log.Info("exit_code_from target reached terminal state by operator request; not shutting down",
					"service", name, "state", state)
				if err := target.WaitLeftTerminal(wctx); err != nil {
					return
				}
				continue
			}
			o.log.Info("exit_code_from terminal", "service", name, "state", state)
			once.Do(func() { close(earlyCh) })
			return
		}
	}()
}

// stopAll tears services down in reverse filename order, fully
// draining each filename group before signaling the next. Filename
// order encodes dependency order during boot (e.g. php-fpm at 20_*
// boots after redis at 10_*), so reverse-serial teardown between
// groups lets dependents drain through their dependencies before the
// dependency receives SIGTERM. WITHIN a group (all replicas of the
// same filename), replicas are signaled and awaited in parallel:
// they are by definition the same logical service and have no flush
// ordering between each other, so making them sequential would
// multiply shutdown time by N for no semantic gain. Per-runner
// SIGKILL escalation (handleStopKillTimeout) bounds any stuck
// replica. ShutdownBudget reports a per-group conservative total so
// the outer runSupervise wait covers stopAll exactly.
func (o *Orchestrator) stopAll() {
	// Latch shutdown and snapshot in one critical section: anything
	// registered before the flag flipped is included in the snapshot
	// and stopped below; anything arriving after sees o.stopping and
	// refuses. Without the latch, a detached reload boot, autoscale
	// commit, or `zpctl start` could spawn a child after its group
	// was already processed here, and that child would never be
	// stopped gracefully.
	o.mu.Lock()
	o.stopping = true
	snap := append([]*Runner(nil), o.runners...)
	// Latch every runner too, in the same critical section: the
	// stopping flag is checked only at entry points, so a restart or
	// start already past its entry check (a `zpctl restart` in its stop
	// half, a reload_on_change fanout) would otherwise respawn the
	// child after this teardown stopped it.
	for _, r := range snap {
		r.setShuttingDown(true)
	}
	o.mu.Unlock()

	// snap is sorted by (filename, replicaIndex). Tear groups down in
	// reverse filename order so dependents drain before the dependencies
	// they sit on top of; replicas within a group stop in parallel.
	groups := groupByFilename(snap)
	for i := len(groups) - 1; i >= 0; i-- {
		o.stopRunnerGroup(context.Background(), groups[i])
	}
}

// stopRunnerGroup signals and awaits every runner in a single
// filename group in parallel. All replicas of a filename share the
// same stop_timeout (they share the spec), so a single timeout
// covers the group; per-runner SIGKILL escalation bounds any stuck
// replica. Skips runners already in a terminal state.
func (o *Orchestrator) stopRunnerGroup(ctx context.Context, group []*Runner) {
	if len(group) == 0 {
		return
	}
	timeout := group[0].Cfg().StopTimeout.Std() + reapGrace
	gctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var wg sync.WaitGroup
	for _, r := range group {
		// Pending is deliberately NOT skipped: a queued cmdStart (the
		// cmds channel is buffered) can still spawn a Pending runner
		// after this walk, and Stop on Pending is cheap. Because cmds
		// is FIFO, a racing queued start is immediately followed by
		// this stop, so the spawned child is still torn down.
		switch r.State() {
		case StateStopped, StateFatal:
			continue
		}
		wg.Add(1)
		go func(r *Runner) {
			defer wg.Done()
			name := r.DisplayName()
			o.log.Info("stop: signaling", "service", name)
			if err := r.StopCtx(gctx); err != nil {
				o.log.Warn("stop signal could not be delivered", "service", name, "err", err)
				return
			}
			if _, err := r.WaitTerminal(gctx); err != nil {
				o.log.Error("service did not terminate even after SIGKILL escalation",
					"service", name, "state", r.State(), "err", err)
			}
		}(r)
	}
	wg.Wait()
}

// ServicesStopBudget is the services' share of ShutdownBudget for a
// config, computed from the config rather than the live runner set so it
// is right before Run has registered anything: one (stop_timeout +
// reapGrace) per service file, without shutdownHeadroom. Machine mode
// compares this against the machine's stop timeout; the headroom covers
// only the exit path and would otherwise flag every timeout under 30s.
func ServicesStopBudget(services []config.Service) time.Duration {
	var total time.Duration
	for _, s := range services {
		total += s.StopTimeout.Std() + reapGrace
	}
	return total
}

// ShutdownBudget reports the conservative wall-clock budget that
// stopAll needs against the *current* runner set. runSupervise calls
// this at signal time so reload-induced changes (added services,
// bumped stop_timeouts) are honored: the previous boot-time snapshot
// could expire mid-teardown and cause the runtime to hard-kill PID 1
// before the configured grace window finished.
//
// Budget is per-filename-group rather than per-runner, matching
// stopAll's parallel-within-group / serial-between-groups schedule.
// With replicas = N a service contributes one (stop_timeout +
// reapGrace) to the total, not N: the kernel sees N parallel signals
// and they finish concurrently.
func (o *Orchestrator) ShutdownBudget() time.Duration {
	o.mu.RLock()
	defer o.mu.RUnlock()
	// o.runners is kept filename-sorted by sortRunners on every
	// registration, which is groupByFilename's documented precondition;
	// using it here keeps the "one budget unit per logical service"
	// rule in the same place stopAll and applyReloadDiff read it from.
	total := shutdownHeadroom
	for _, g := range groupByFilename(o.runners) {
		total += g[0].Cfg().StopTimeout.Std() + reapGrace
	}
	return total
}

// spawnRunnerGoroutine launches r's Run loop against parent.
//
// The caller MUST already have done wg.Add(1) for this runner inside
// the SAME o.mu critical section as its o.stopping check, and must
// have verified parent/wg are non-nil there. Two separate hazards make
// that non-negotiable:
//
//   - An unlocked Add can race Run's deferred wg.Wait at a zero
//     counter, which panics with "WaitGroup misuse"; in PID 1 that
//     kills the container mid-shutdown. Same rule OnResourceChange
//     follows, documented in CLAUDE.md.
//   - Before Run's setup block publishes them, runnerCtx and wg are
//     nil, and this function would panic on context.WithCancel(nil)
//     and then nil-deref the WaitGroup.
//
// Taking parent and wg as arguments rather than re-reading the fields
// is what makes both preconditions checkable at the single call site
// that owns the lock.
func (o *Orchestrator) spawnRunnerGoroutine(r *Runner, parent context.Context, wg *sync.WaitGroup) {
	runCtx, cancel := context.WithCancel(parent)
	r.setRunCancel(cancel)
	go func() {
		defer wg.Done()
		r.Run(runCtx)
	}()
}

// BootTimeout returns the configured global boot timeout. The control
// server uses it to size the dispatch budget for `start --wait` /
// `restart --wait`, which legitimately run until a service reaches
// RUNNING (bounded by this) plus its readiness probe timeout.
func (o *Orchestrator) BootTimeout() time.Duration {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.cfg.Globals.BootTimeout.Std()
}

// GlobalsEnv returns a copy-free reference to the running globals [env]
// map. Used by the control server to tell whether a scoped update left
// a globals change deferred. Read under the orchestrator lock; callers
// must not mutate the returned map.
func (o *Orchestrator) GlobalsEnv() map[string]string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.cfg.Globals.Env
}

// removeServiceGroup stops every runner in a filename group in
// parallel and, for each one that successfully terminated,
// deregisters it from o.runners under a single critical section.
// On stop failure (StopCtx couldn't be delivered, or WaitTerminal
// expired even after SIGKILL escalation) the affected runner stays
// registered so its Run goroutine keeps tracking the still-live
// child; the next reload diff will see it and retry. Dropping a
// runner whose process is still up would leak an unmanaged child
// under PID 1 with no zpctl handle.
//
// Returns a per-runner error slice (nil on success). Callers
// iterate this to log/collect failures.
//
// Parallelism within a group matters at scale: with replicas = 64
// and the default 10s stop_timeout, sequential removal would burn
// ~16 minutes per service group on stuck children. All replicas of
// one filename share the same spec (hence the same stop_timeout),
// and they have no inter-replica flush dependency, so signaling and
// awaiting them concurrently is correct.
func (o *Orchestrator) removeServiceGroup(ctx context.Context, group []*Runner) []error {
	if len(group) == 0 {
		return nil
	}
	timeout := group[0].Cfg().StopTimeout.Std() + reapGrace
	errs := make([]error, len(group))

	var wg sync.WaitGroup
	for i, r := range group {
		wg.Add(1)
		go func(i int, r *Runner) {
			defer wg.Done()
			name := r.DisplayName()
			o.log.Info("reload: removing", "service", name)
			// Latch first: a `zpctl start` racing this removal must be
			// refused whether it lands before the stop (handleStart sees
			// the latch), in the WaitTerminal window, or after cancelRun
			// (Run's select can still drain a queued start before it
			// observes cancellation). Without the latch, a start landing
			// after WaitTerminal respawns the child and the deregistration
			// below hands PID 1 a live unmanaged process.
			r.markRemoving()
			wctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if err := r.StopCtx(wctx); err != nil {
				errs[i] = fmt.Errorf("%s: stop send: %w", name, err)
				r.clearRemoving()
				return
			}
			if _, err := r.WaitTerminal(wctx); err != nil {
				errs[i] = fmt.Errorf("%s did not terminate within stop_timeout (state=%s): %w", name, r.State(), err)
				r.clearRemoving()
				return
			}
			// Cancel the runner's Run goroutine so it exits and the
			// Runner becomes garbage-collectible. Only safe now that
			// the child is gone.
			r.cancelRun()
		}(i, r)
	}
	wg.Wait()

	// Deregister successes under one critical section. Single pass
	// over o.runners filtering out the removeSet so a remove of K
	// runners is O(N+K) rather than O(N*K); important when
	// MaxReplicas grows or many services are deleted in one reload.
	// Trailing slots are nil'd, matching the original copy+nil+
	// truncate pattern. Without that, the removed *Runner stays
	// referenced from the backing array's tail and leaks until the
	// slice grows past cap.
	removeSet := make(map[*Runner]struct{}, len(group))
	for idx, r := range group {
		if errs[idx] == nil {
			removeSet[r] = struct{}{}
		}
	}
	if len(removeSet) == 0 {
		return errs
	}
	o.mu.Lock()
	keep := o.runners[:0]
	for _, x := range o.runners {
		if _, drop := removeSet[x]; drop {
			continue
		}
		keep = append(keep, x)
	}
	for i := len(keep); i < len(o.runners); i++ {
		o.runners[i] = nil
	}
	o.runners = keep
	o.mu.Unlock()
	return errs
}

// findRunnerLocked: caller must hold o.mu (read or write). Match is
// by cfg.Name only; for replicated services this returns the first
// replica. Callers that need replica granularity should use
// snapshotRunners + resolveTarget instead. The only production
// caller is exitCode, which is guarded at config load against
// targeting a replicated service.
func (o *Orchestrator) findRunnerLocked(name string) *Runner {
	for _, r := range o.runners {
		if r.Cfg().Name == name {
			return r
		}
	}
	return nil
}

// snapshotRunners returns a snapshot of the current runners slice,
// safe to iterate without holding the orchestrator's lock. Used by
// the control server to avoid racing Reload.
func (o *Orchestrator) snapshotRunners() []*Runner {
	o.mu.RLock()
	defer o.mu.RUnlock()
	out := make([]*Runner, len(o.runners))
	copy(out, o.runners)
	return out
}

// LogTargets lists the log files the registered runners write to,
// with their rotation limits, for the rotation loop. Paths are the
// per-replica expanded ones and are deduplicated: replicas share a
// file by default and a service may point both streams at one path.
// On a conflict the first runner in filename order sets the limits.
func (o *Orchestrator) LogTargets() []logrotate.Target {
	var out []logrotate.Target
	seen := make(map[string]bool)
	for _, r := range o.snapshotRunners() {
		l := r.Cfg().Log
		for _, p := range []string{l.Stdout, l.Stderr} {
			if !config.IsLogFile(p) || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, logrotate.Target{
				Path:     p,
				MaxSize:  l.RotateSize(),
				MaxAge:   l.RotateAge(),
				Backups:  l.RotateBackups(),
				Compress: l.RotateCompress(),
			})
		}
	}
	return out
}

// configDir returns the directory the most recently loaded config came
// from. Used by cmdUpdate to know where to reread the config from.
func (o *Orchestrator) configDir() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.cfg.Dir
}

// ExitOOMKilled reports whether the exit_code_from target's last exit,
// the one exitCode reports, was an OOM kill.
func (o *Orchestrator) ExitOOMKilled() bool {
	o.mu.RLock()
	name := o.cfg.Globals.ExitCodeFrom
	r := o.findRunnerLocked(name)
	o.mu.RUnlock()
	if name == "default" || r == nil {
		return false
	}
	return r.LastExit().OOMKilled
}

func (o *Orchestrator) exitCode() int {
	o.mu.RLock()
	name := o.cfg.Globals.ExitCodeFrom
	r := o.findRunnerLocked(name)
	o.mu.RUnlock()
	if name == "default" {
		return 0
	}
	if r == nil {
		return 0
	}
	info := r.LastExit()
	if info.Signaled {
		return 128 + int(info.Signal)
	}
	return info.ExitCode
}

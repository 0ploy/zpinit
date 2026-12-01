package supervisor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/handover"
	"github.com/0ploy/zpinit/internal/reaper"
)

// This file is the supervisor's half of the in-place upgrade (`zpctl
// upgrade`, driven from cmd/zpinit/upgrade.go). The outgoing image
// brings the supervisor to a standstill and exports every instance
// (Quiesce, FreezeRunners); the incoming image is handed that list and
// carries on from it instead of booting (SetTakeover).
//
// The standstill is the hard part. An upgrade replaces the process
// image, and whatever a goroutine was in the middle of is simply gone
// afterwards: a restart between its stop and its start would leave the
// service stopped for good, a boot queued behind a readiness probe
// would never run, a child spawned after the list was taken would be in
// nobody's list. So the upgrade only goes ahead when nothing is in
// flight, and "nothing in flight" is established in layers, each of
// which stays shut until Release:
//
//  1. The op gate (beginOp): control verbs that change something are
//     refused, and none may be running.
//  2. reloadMu and reloadBootMu, both by TryLock: no reload, no
//     autoscale planning, no boot of an added service.
//  3. Every Run loop parked (cmdFreeze), after settling an exit it had
//     already been handed. From here no runner spawns, signals, or
//     changes state.
//
// Anything short of that is ErrBusy, and the caller tells the operator
// to try again.

// ErrBusy means the supervisor could not be brought to a standstill
// right now. Nothing was changed; the same request can succeed a
// moment later.
var ErrBusy = errors.New("busy")

func busyf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBusy, fmt.Sprintf(format, a...))
}

// errUpgrading is what a state-changing control verb gets while an
// upgrade holds the supervisor still.
var errUpgrading = errors.New("an upgrade is in progress; try again in a moment")

// beginOp registers a state-changing operation (a control verb). It
// returns false while an upgrade holds the supervisor still; the caller
// refuses the request. Every true return is paired with endOp.
func (o *Orchestrator) beginOp() bool {
	o.opMu.Lock()
	defer o.opMu.Unlock()
	if o.quiesced {
		return false
	}
	o.ops++
	return true
}

// enterOp registers an operation that cannot be refused: a resource
// change from the watcher. It may start while an upgrade is under way,
// because its first act is to take reloadMu, which the upgrade holds:
// it then waits there, having done nothing, and either dies with the
// old image or goes ahead after Release.
func (o *Orchestrator) enterOp() {
	o.opMu.Lock()
	o.ops++
	o.opMu.Unlock()
}

func (o *Orchestrator) endOp() {
	o.opMu.Lock()
	o.ops--
	o.opMu.Unlock()
}

// HoldOp is beginOp for work outside this package that an upgrade must
// not cut in two, such as a log rotation pass: ok false means an
// upgrade is under way and the work should be skipped for now; on ok
// true the caller calls release when it is done.
func (o *Orchestrator) HoldOp() (release func(), ok bool) {
	if !o.beginOp() {
		return nil, false
	}
	return o.endOp, true
}

// Quiesced is a supervisor held still for an upgrade. Release lets it
// go again; if the upgrade succeeds the process image is replaced and
// Release is never called.
type Quiesced struct {
	o *Orchestrator

	mu       sync.Mutex
	thaws    []func()
	released bool
}

// Quiesce closes the op gate and takes the reload locks. It fails with
// ErrBusy, changing nothing, if anything is in flight.
func (o *Orchestrator) Quiesce() (*Quiesced, error) {
	o.opMu.Lock()
	switch {
	case o.quiesced:
		o.opMu.Unlock()
		return nil, busyf("another upgrade is in progress")
	case o.ops > 0:
		o.opMu.Unlock()
		return nil, busyf("a control operation or resource change is still being applied")
	}
	o.quiesced = true
	o.opMu.Unlock()

	reopen := func() {
		o.opMu.Lock()
		o.quiesced = false
		o.opMu.Unlock()
	}
	if !o.reloadMu.TryLock() {
		reopen()
		return nil, busyf("a config reload is in progress")
	}
	if !o.reloadBootMu.TryLock() {
		o.reloadMu.Unlock()
		reopen()
		return nil, busyf("services are still booting")
	}
	q := &Quiesced{o: o}

	o.mu.RLock()
	stopping, running := o.stopping, o.runnerCtx != nil
	o.mu.RUnlock()
	switch {
	case stopping:
		q.Release()
		return nil, errShuttingDown
	case !running:
		q.Release()
		return nil, busyf("the supervisor is still starting")
	}
	return q, nil
}

// Release thaws every parked runner, returns the reload locks and
// reopens the op gate. Idempotent.
func (q *Quiesced) Release() {
	q.mu.Lock()
	if q.released {
		q.mu.Unlock()
		return
	}
	q.released = true
	thaws := q.thaws
	q.thaws = nil
	q.mu.Unlock()

	for _, thaw := range thaws {
		thaw()
	}
	q.o.reloadBootMu.Unlock()
	q.o.reloadMu.Unlock()
	q.o.opMu.Lock()
	q.o.quiesced = false
	q.o.opMu.Unlock()
}

// ConfigDrift reports how the configuration on disk differs from the
// one the services are running with, or nil when it does not.
//
// The upgrade hands the next image the configuration as text, and the
// only text there is is the disk's. So the disk has to say what is
// running: an edit that `zpctl update` has not applied yet would
// otherwise become the running configuration without anything being
// restarted, and zpinit would from then on believe its services run
// with settings they were never started with.
//
// It is stricter than the reload diff in one place: a changed file of a
// `reloadable = false` service counts too. A reload leaves such a
// service alone and keeps its old spec; a takeover would silently swap
// the spec underneath it.
func (q *Quiesced) ConfigDrift(disk *config.Config) error {
	o := q.o
	o.mu.RLock()
	defer o.mu.RUnlock()

	running := map[string]config.Service{}
	for _, r := range o.runners {
		sp := r.Spec()
		running[sp.Filename] = sp
	}
	onDisk := map[string]config.Service{}
	for _, s := range disk.Services {
		onDisk[s.Filename] = s
	}
	skipped := map[string]error{}
	for _, fe := range disk.SkippedFiles {
		skipped[fe.File] = fe.Err
	}

	var drift []string
	for fn, sp := range running {
		ds, ok := onDisk[fn]
		switch {
		case !ok && skipped[fn] != nil:
			drift = append(drift, fmt.Sprintf("%s does not load (%v)", fn, skipped[fn]))
		case !ok:
			drift = append(drift, fn+" was removed")
		case !servicesEqual(sp, ds) && !sp.IsReloadable():
			drift = append(drift, fn+" changed (reloadable = false: revert the file, `zpctl update` will not apply it)")
		case !servicesEqual(sp, ds):
			drift = append(drift, fn+" changed")
		}
	}
	for fn := range onDisk {
		if _, ok := running[fn]; !ok {
			drift = append(drift, fn+" was added")
		}
	}
	if !envMapsEqual(o.cfg.Globals.Env, disk.Globals.Env) {
		drift = append(drift, "zpinit.toml [env] changed")
	}
	if len(drift) == 0 {
		return nil
	}
	sort.Strings(drift)
	return fmt.Errorf("the configuration on disk is not the one that is running: %s", strings.Join(drift, "; "))
}

// Preview exports every instance without parking anything. The result
// can be stale a moment later; it is what the pre-flight check of the
// new binary is fed, which cares about the shape and the configuration,
// not about which PID is current.
func (q *Quiesced) Preview() []handover.Runner {
	snap := q.o.snapshotRunners()
	out := make([]handover.Runner, len(snap))
	for i, r := range snap {
		out[i] = r.export()
	}
	return out
}

// FreezeRunners parks every Run loop and returns the instances as they
// stand. On success they stay parked until Release (or until the
// process image is replaced). On failure everything parked so far is
// thawed again and the error is ErrBusy.
//
// The caller must have stopped the reap loop first. A parking runner
// settles an exit it was already handed, so its export never names a
// PID that is gone; an exit reaped after that would be delivered to a
// loop that no longer listens, and lost with the old image.
func (q *Quiesced) FreezeRunners(timeout time.Duration) ([]handover.Runner, error) {
	snap := q.o.snapshotRunners()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	states := make([]handover.Runner, len(snap))
	errs := make([]error, len(snap))
	thaws := make([]func(), len(snap))
	var wg sync.WaitGroup
	for i, r := range snap {
		wg.Add(1)
		go func(i int, r *Runner) {
			defer wg.Done()
			states[i], thaws[i], errs[i] = r.freeze(ctx)
		}(i, r)
	}
	wg.Wait()

	q.mu.Lock()
	for _, thaw := range thaws {
		if thaw != nil {
			q.thaws = append(q.thaws, thaw)
		}
	}
	q.mu.Unlock()

	fail := func(err error) ([]handover.Runner, error) {
		q.thawRunners()
		return nil, err
	}
	for i, err := range errs {
		if err != nil {
			return fail(busyf("%s did not come to rest in time", snap[i].DisplayName()))
		}
	}
	for _, st := range states {
		switch State(st.State) {
		case StateStopping, StateStarting:
			return fail(busyf("%s is %s", st.Name, st.State))
		case StatePending:
			// Registered but not started: its boot is queued behind
			// another service's and would be lost with this image.
			return fail(busyf("%s has not been started yet", st.Name))
		}
	}
	return states, nil
}

// thawRunners lets the parked Run loops go again while keeping the
// gate and the locks.
func (q *Quiesced) thawRunners() {
	q.mu.Lock()
	thaws := q.thaws
	q.thaws = nil
	q.mu.Unlock()
	for _, thaw := range thaws {
		thaw()
	}
}

// freezeReq is the payload of cmdFreeze: where the parked loop reports
// its state, and the channel whose close lets it go again.
type freezeReq struct {
	state chan handover.Runner
	thaw  chan struct{}
}

// freeze asks the Run loop to park and returns the instance as the loop
// itself saw it between two events, never mid-transition. thaw resumes
// the loop and is safe to call more than once.
func (r *Runner) freeze(ctx context.Context) (handover.Runner, func(), error) {
	f := &freezeReq{state: make(chan handover.Runner, 1), thaw: make(chan struct{})}
	thaw := sync.OnceFunc(func() { close(f.thaw) })
	select {
	case r.cmds <- command{kind: cmdFreeze, freeze: f}:
	case <-ctx.Done():
		return handover.Runner{}, nil, ctx.Err()
	}
	select {
	case st := <-f.state:
		return st, thaw, nil
	case <-ctx.Done():
		// The request is queued and parks the loop whenever it gets to
		// it. Thaw now, so that park returns at once.
		thaw()
		return handover.Runner{}, nil, ctx.Err()
	}
}

// park is cmdFreeze's handler, on the Run goroutine. It reports true
// when ctx ended while parked (Run then returns).
func (r *Runner) park(ctx context.Context, f *freezeReq, timers *runnerTimers) bool {
	// An exit the reaper already delivered is part of the present: the
	// child is reaped and its PID is free for reuse. Settle it before
	// reporting, the way the loop would have on its next turn.
	if p := r.currentProcess(); p != nil {
		select {
		case info := <-p.Exit():
			timers.cancelStopKill()
			r.handleExit(info, timers)
		default:
		}
	}
	f.state <- r.export()
	select {
	case <-f.thaw:
		return false
	case <-ctx.Done():
		return true
	}
}

// export renders the runner as a handover record.
func (r *Runner) export() handover.Runner {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := handover.Runner{
		File:            r.cfg.Filename,
		Index:           r.replicaIndex,
		Name:            r.DisplayName(),
		State:           string(r.state),
		UpSince:         r.upSince,
		Crashes:         r.crashes,
		NextDelay:       r.nextDelay,
		TotalSpawns:     r.totalSpawns,
		Ready:           r.readyPassed,
		StoppedManually: r.stoppedManually,
		LastExit: handover.Exit{
			PID:       r.lastExit.PID,
			ExitCode:  r.lastExit.ExitCode,
			Signal:    int(r.lastExit.Signal),
			Signaled:  r.lastExit.Signaled,
			OOMKilled: r.lastExit.OOMKilled,
		},
		LastTerminal: handover.Terminal{
			State:  string(r.lastTerminal.State),
			Manual: r.lastTerminal.Manual,
			Valid:  r.lastTerminal.Valid,
		},
	}
	if r.process != nil {
		rec.PID = r.process.PID()
		if p, ok := r.process.(pdeathsigger); ok {
			rec.Pdeathsig = p.Pdeathsig()
		}
	}
	return rec
}

// restore puts a freshly constructed runner into the state its
// predecessor in the previous image was handed over in. proc is the
// adopted child for a record with a PID. Must run before the runner's
// Run goroutine starts.
//
// It reports false when there is nothing to carry on from (an instance
// that was never started): the caller then boots the runner like any
// new service.
//
// A record with a PID is taken over as running whatever its state
// says. The states this build exports with a PID are running only, but
// a live child is never dropped over a label a later version invented.
func (r *Runner) restore(rec handover.Runner, proc Process) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	state := State(rec.State)
	switch {
	case rec.PID > 0 && proc != nil:
		r.state = StateRunning
		r.process = proc
		r.upSince = rec.UpSince
	case state == StateBackoff:
		r.state = StateBackoff
		r.rearmBackoff = true
	case state == StateStopped || state == StateFatal:
		r.state = state
	default:
		return false
	}
	r.crashes = rec.Crashes
	r.nextDelay = rec.NextDelay
	r.totalSpawns = rec.TotalSpawns
	r.readyPassed = rec.Ready
	r.stoppedManually = rec.StoppedManually
	r.lastExit = reaper.ExitInfo{
		PID:       rec.LastExit.PID,
		ExitCode:  rec.LastExit.ExitCode,
		Signal:    syscall.Signal(rec.LastExit.Signal),
		Signaled:  rec.LastExit.Signaled,
		OOMKilled: rec.LastExit.OOMKilled,
	}
	r.lastTerminal = TerminalInfo{
		State:  State(rec.LastTerminal.State),
		Manual: rec.LastTerminal.Manual,
		Valid:  rec.LastTerminal.Valid,
	}
	r.adopted = true
	return true
}

func (r *Runner) wasAdopted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.adopted
}

func (r *Runner) takeRearmBackoff() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.rearmBackoff
	r.rearmBackoff = false
	return v
}

// InstanceKey identifies a service instance across the handover.
type InstanceKey struct {
	File  string
	Index int
}

// Takeover is what an incoming image gives its orchestrator instead of
// a boot: the instances the previous image exported, and the adopted
// child of each one that has a PID. The children must already be
// registered with the reaper (reaper.Adopt), and the reap loop must not
// have started before that.
type Takeover struct {
	Records []handover.Runner
	Procs   map[InstanceKey]Process
}

// SetTakeover makes the next Run carry on from t rather than boot.
// Instances in t are restored in place; a configured service instance
// that t does not mention is started the ordinary way, and no failure
// to start one ends the supervisor: after a takeover there are running
// services to look after, which a boot failure's "stop everything and
// exit" would kill.
func (o *Orchestrator) SetTakeover(t *Takeover) {
	o.mu.Lock()
	o.takeover = t
	o.takeoverDone = make(chan struct{})
	o.takeoverRestored, o.takeoverStarted = 0, 0
	o.mu.Unlock()
}

// TakeoverDone is closed once Run has restored every handed-over
// instance and its runners are live. Nil (blocks forever) without a
// SetTakeover.
func (o *Orchestrator) TakeoverDone() <-chan struct{} {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.takeoverDone
}

// TakeoverCounts reports how many instances Run restored and how many
// it had to start itself. Valid once TakeoverDone is closed.
func (o *Orchestrator) TakeoverCounts() (restored, started int) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.takeoverRestored, o.takeoverStarted
}

// buildTakeoverRunnersLocked is Run's runner construction for a
// takeover. Caller holds o.mu for writing.
//
// One runner per instance the config calls for, plus one per handed-
// over instance the config does not call for by index (an auto
// service's replica set can have holes after a failed scale-down; the
// scaler evens it out afterwards). For an auto service the handed-over
// set IS the current size: the count it was scaled to is the scaler's
// state, not the config's.
func (o *Orchestrator) buildTakeoverRunnersLocked(t *Takeover) []*Runner {
	byFile := map[string]map[int]handover.Runner{}
	for _, rec := range t.Records {
		if byFile[rec.File] == nil {
			byFile[rec.File] = map[int]handover.Runner{}
		}
		if _, dup := byFile[rec.File][rec.Index]; !dup {
			byFile[rec.File][rec.Index] = rec
		}
	}

	var out []*Runner
	for i := range o.cfg.Services {
		recs := byFile[o.cfg.Services[i].Filename]
		delete(byFile, o.cfg.Services[i].Filename)

		want := map[int]bool{}
		if auto := o.cfg.Services[i].Replicas.Auto; !auto || len(recs) == 0 {
			n := o.cfg.Services[i].Replicas.N
			if n < 1 {
				n = 1
			}
			for k := 0; k < n; k++ {
				want[k] = true
			}
		}
		for idx := range recs {
			want[idx] = true
		}
		if o.cfg.Services[i].Replicas.Auto {
			o.cfg.Services[i].Replicas.N = len(want)
		}
		svc := o.cfg.Services[i]

		indices := make([]int, 0, len(want))
		for idx := range want {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		replicated := svc.Replicas.IsReplicated()
		for _, idx := range indices {
			r := newReplicaRunner(svc, idx, replicated, o.baseEnv, o.spawner, o.clock, o.log)
			rec, handed := recs[idx]
			if handed && r.restore(rec, t.Procs[InstanceKey{File: svc.Filename, Index: idx}]) {
				o.takeoverRestored++
			} else {
				o.takeoverStarted++
			}
			out = append(out, r)
		}
	}
	// Unreachable when the pre-flight check passed (it refuses a state
	// with an instance the config has no service for). Loud if it ever
	// happens: these children are reaped when they die but nothing
	// restarts or stops them.
	for file, recs := range byFile {
		o.log.Error("takeover: no service file for handed-over instances; they keep running unsupervised",
			"file", file, "instances", len(recs))
	}
	return out
}

// reconcileAutoScale brings every auto service to the size the current
// resource snapshot calls for. Run after a takeover: the handed-over
// replica counts were right for the previous image's last snapshot,
// and a change that arrived while the supervisor was held still for
// the upgrade was dropped with the old image.
func (o *Orchestrator) reconcileAutoScale() {
	defer recoverLog(o.log, "takeover autoscale")
	o.enterOp()
	defer o.endOp()
	o.reloadMu.Lock()
	o.mu.RLock()
	snap := o.currentSnapshot
	o.mu.RUnlock()
	actions, baseEnv := o.planAutoScale(snap)
	o.reloadMu.Unlock()
	o.applyAutoScale(context.Background(), actions, baseEnv)
}

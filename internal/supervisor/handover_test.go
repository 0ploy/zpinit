package supervisor

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/ctlproto"
	"github.com/0ploy/zpinit/internal/handover"
	"github.com/0ploy/zpinit/internal/reaper"
	"github.com/0ploy/zpinit/internal/resources"
)

// waitRunner polls until the named runner (display name) is in want.
func waitRunner(t *testing.T, o *Orchestrator, name string, want State) *Runner {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last State
	for time.Now().Before(deadline) {
		for _, r := range o.snapshotRunners() {
			if r.DisplayName() == name {
				if last = r.State(); last == want {
					return r
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s is %q, want %q", name, last, want)
	return nil
}

// A frozen runner reports its state and then does nothing at all, not
// even with an exit that arrives meanwhile, until it is thawed.
func TestRunnerFreeze_ParksUntilThawed(t *testing.T) {
	f := newFixture(t, config.Service{Command: []string{"x"}, Restart: config.RestartAlways})
	f.runner.Start()
	f.waitState(StateRunning, 2*time.Second)
	p := f.nextProcess(time.Second)

	rec, thaw, err := f.runner.freeze(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != string(StateRunning) || rec.PID != p.PID() || rec.TotalSpawns != 1 {
		t.Fatalf("export = %+v, want running pid %d with one spawn", rec, p.PID())
	}

	p.pushExit(reaper.ExitInfo{ExitCode: 1})
	time.Sleep(50 * time.Millisecond)
	if s := f.runner.State(); s != StateRunning {
		t.Fatalf("frozen runner moved to %s on an exit", s)
	}

	thaw()
	thaw() // idempotent
	f.waitState(StateBackoff, 2*time.Second)
}

// An exit the reaper delivered before the freeze is settled first: the
// export must never name a PID that has already been reaped.
func TestRunnerPark_SettlesADeliveredExit(t *testing.T) {
	r := NewRunner(config.Service{
		Name: "svc", Filename: "svc.toml", Command: []string{"x"},
		Restart: config.RestartAlways, BackoffInitial: config.Duration(time.Second), BackoffMax: config.Duration(time.Second),
	}, nil, 0, nil, newFakeClock(time.Unix(0, 0)), testLog())
	p := newFakeProcess(77)
	r.state, r.process = StateRunning, p
	p.pushExit(reaper.ExitInfo{ExitCode: 3})

	f := &freezeReq{state: make(chan handover.Runner, 1), thaw: make(chan struct{})}
	close(f.thaw)
	if stop := r.park(context.Background(), f, &runnerTimers{}); stop {
		t.Fatal("park reported ctx done")
	}
	rec := <-f.state
	if rec.PID != 0 || rec.State != string(StateBackoff) {
		t.Errorf("export = state %q pid %d, want backoff without a PID", rec.State, rec.PID)
	}
	if rec.LastExit.PID != 77 || rec.LastExit.ExitCode != 3 || rec.Crashes != 1 {
		t.Errorf("export lost the exit: %+v", rec)
	}
}

// What one image exports, the next restores to the same thing.
func TestRunnerExportRestoreRoundTrip(t *testing.T) {
	svc := config.Service{
		Name: "svc", Filename: "10_svc.toml", Command: []string{"x"},
		Restart: config.RestartAlways, BackoffInitial: config.Duration(time.Second), BackoffMax: config.Duration(8 * time.Second),
	}
	old := NewRunner(svc, nil, 2, nil, newFakeClock(time.Unix(100, 0)), testLog())
	old.state, old.process = StateRunning, newFakeProcess(4242)
	old.upSince = time.Unix(90, 0)
	old.crashes, old.nextDelay, old.totalSpawns, old.readyPassed = 2, 4*time.Second, 7, true
	old.lastExit = reaper.ExitInfo{PID: 4000, Signaled: true, Signal: syscall.SIGSEGV}
	old.lastTerminal = TerminalInfo{State: StateStopped, Manual: true, Valid: true}
	rec := old.export()

	// Through the wire format, as it really travels.
	st := &handover.State{Runners: []handover.Runner{rec}}
	blob, err := st.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	back, err := handover.Unmarshal(blob)
	if err != nil {
		t.Fatal(err)
	}

	nu := NewRunner(svc, nil, 2, nil, newFakeClock(time.Unix(200, 0)), testLog())
	if !nu.restore(back.Runners[0], newFakeProcess(4242)) {
		t.Fatal("restore refused a running record")
	}
	got := nu.export()
	if !got.UpSince.Equal(rec.UpSince) {
		t.Errorf("UpSince = %v, want %v", got.UpSince, rec.UpSince)
	}
	got.UpSince, rec.UpSince = time.Time{}, time.Time{}
	if got != rec {
		t.Errorf("restored runner exports\n %+v\nwant\n %+v", got, rec)
	}
	if !nu.wasAdopted() {
		t.Error("restored runner is not marked adopted")
	}
}

func TestRunnerRestore_States(t *testing.T) {
	svc := config.Service{Name: "svc", Filename: "svc.toml", Command: []string{"x"}}
	mk := func() *Runner { return NewRunner(svc, nil, 0, nil, newFakeClock(time.Unix(0, 0)), testLog()) }

	t.Run("stopped by hand", func(t *testing.T) {
		r := mk()
		ok := r.restore(handover.Runner{
			State: "stopped", StoppedManually: true,
			LastTerminal: handover.Terminal{State: "stopped", Manual: true, Valid: true},
		}, nil)
		snap := r.Snapshot()
		if !ok || snap.State != StateStopped || !snap.Manual || !r.LastTerminal().Manual {
			t.Errorf("restore = %v, snapshot %+v", ok, snap)
		}
	})
	t.Run("fatal", func(t *testing.T) {
		r := mk()
		if ok := r.restore(handover.Runner{State: "fatal", Crashes: 5}, nil); !ok || r.State() != StateFatal {
			t.Errorf("restore = %v, state %s", ok, r.State())
		}
	})
	t.Run("never started", func(t *testing.T) {
		r := mk()
		if ok := r.restore(handover.Runner{State: "pending"}, nil); ok || r.wasAdopted() || r.State() != StatePending {
			t.Errorf("a pending record was restored (ok=%v, state %s); it has to be booted", ok, r.State())
		}
	})
	t.Run("a PID wins over an unknown state", func(t *testing.T) {
		r := mk()
		if ok := r.restore(handover.Runner{State: "something-new", PID: 9}, newFakeProcess(9)); !ok || r.State() != StateRunning || r.PID() != 9 {
			t.Errorf("restore = %v, state %s pid %d; a live child must be kept", ok, r.State(), r.PID())
		}
	})
	t.Run("a running record without its child is not restored", func(t *testing.T) {
		r := mk()
		if ok := r.restore(handover.Runner{State: "running", PID: 9}, nil); ok {
			t.Error("restored a running record with no process")
		}
	})
}

// An instance handed over while waiting to respawn respawns: the timer
// did not cross the exec, so Run starts a new one.
func TestRunnerRestore_BackoffRespawns(t *testing.T) {
	f := &testFixture{t: t, clock: newFakeClock(time.Unix(0, 0)), procs: make(chan *fakeProcess, 4)}
	spawn := func(config.Service, []string) (Process, error) {
		p := newFakeProcess(2000)
		f.procs <- p
		return p, nil
	}
	r := NewRunner(config.Service{
		Name: "svc", Filename: "svc.toml", Command: []string{"x"}, Restart: config.RestartAlways,
		BackoffInitial: config.Duration(time.Second), BackoffMax: config.Duration(30 * time.Second),
		BackoffResetAfter: config.Duration(time.Minute), StopSignal: "TERM",
	}, nil, 0, spawn, f.clock, testLog())
	if !r.restore(handover.Runner{State: "backoff", Crashes: 3, NextDelay: 8 * time.Second}, nil) {
		t.Fatal("restore refused a backoff record")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	// Run arms the timer on its own goroutine; advance until it fires.
	deadline := time.Now().Add(3 * time.Second)
	for r.State() != StateRunning && time.Now().Before(deadline) {
		f.clock.Advance(time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	if r.State() != StateRunning {
		t.Fatalf("state %s, want running after the backoff", r.State())
	}
	if c := r.Snapshot().Crashes; c != 3 {
		t.Errorf("crash count %d, want the handed-over 3", c)
	}
}

func runningFixture(t *testing.T, names ...string) (*orchTestFixture, map[string]*fakeProcess, context.CancelFunc) {
	t.Helper()
	var svcs []config.Service
	for _, n := range names {
		svcs = append(svcs, dummyService(n, false))
	}
	f := newOrchFixture(t, svcs, "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.start(ctx)
	procs := map[string]*fakeProcess{}
	for _, n := range names {
		procs[n] = f.nextProcess(2 * time.Second)
		waitRunner(t, f.orch, n, StateRunning)
	}
	// Boot holds reloadBootMu until it has walked every service.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if f.orch.reloadBootMu.TryLock() {
			f.orch.reloadBootMu.Unlock()
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	return f, procs, cancel
}

func TestQuiesce_GateAndLocks(t *testing.T) {
	f, _, _ := runningFixture(t, "a")
	o := f.orch

	// Something in flight: not now.
	if !o.beginOp() {
		t.Fatal("beginOp refused on an idle supervisor")
	}
	if _, err := o.Quiesce(); !errors.Is(err, ErrBusy) {
		t.Fatalf("Quiesce with an op in flight: %v, want ErrBusy", err)
	}
	o.endOp()

	// A reload in progress: not now, and the gate is open again after.
	o.reloadMu.Lock()
	if _, err := o.Quiesce(); !errors.Is(err, ErrBusy) {
		t.Fatalf("Quiesce during a reload: %v, want ErrBusy", err)
	}
	o.reloadMu.Unlock()
	if !o.beginOp() {
		t.Fatal("a refused Quiesce left the op gate shut")
	}
	o.endOp()

	q, err := o.Quiesce()
	if err != nil {
		t.Fatal(err)
	}
	if o.beginOp() {
		t.Error("beginOp succeeded on a quiesced supervisor")
	}
	if _, err := o.Quiesce(); !errors.Is(err, ErrBusy) {
		t.Errorf("second Quiesce: %v, want ErrBusy", err)
	}
	q.Release()
	q.Release() // idempotent
	if !o.beginOp() {
		t.Error("Release did not reopen the op gate")
	}
	o.endOp()
	if !o.reloadMu.TryLock() {
		t.Fatal("Release did not return reloadMu")
	}
	o.reloadMu.Unlock()
}

func TestQuiesce_RefusedWhileStoppingOrBeforeRun(t *testing.T) {
	o := &Orchestrator{log: testLog(), cfg: minimalCfg()}
	if _, err := o.Quiesce(); !errors.Is(err, ErrBusy) {
		t.Errorf("Quiesce before Run: %v, want ErrBusy", err)
	}
	o.stopAll()
	if _, err := o.Quiesce(); !errors.Is(err, errShuttingDown) {
		t.Errorf("Quiesce during shutdown: %v, want errShuttingDown", err)
	}
	if !o.beginOp() {
		t.Error("a refused Quiesce left the op gate shut")
	}
}

func TestFreezeRunners_ExportsAndHolds(t *testing.T) {
	f, procs, _ := runningFixture(t, "a", "b")
	q, err := f.orch.Quiesce()
	if err != nil {
		t.Fatal(err)
	}
	recs, err := q.FreezeRunners(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].Name != "a" || recs[1].Name != "b" {
		t.Fatalf("records = %+v, want a and b in order", recs)
	}
	for _, rec := range recs {
		if rec.State != string(StateRunning) || rec.PID != procs[rec.Name].PID() || rec.File != rec.Name+".toml" {
			t.Errorf("record %+v does not match the running instance", rec)
		}
	}
	// Held: an exit changes nothing until Release.
	procs["a"].pushExit(reaper.ExitInfo{ExitCode: 1})
	time.Sleep(50 * time.Millisecond)
	waitRunner(t, f.orch, "a", StateRunning)
	q.Release()
	waitRunner(t, f.orch, "a", StateBackoff)
}

func TestFreezeRunners_BusyWhileAServiceIsStopping(t *testing.T) {
	f, _, _ := runningFixture(t, "a", "b")
	a := waitRunner(t, f.orch, "a", StateRunning)
	// The fake process ignores the stop signal, so a stays in Stopping.
	go func() { _ = a.StopCtx(context.Background()) }()
	waitRunner(t, f.orch, "a", StateStopping)

	q, err := f.orch.Quiesce()
	if err != nil {
		t.Fatal(err)
	}
	defer q.Release()
	if _, err := q.FreezeRunners(2 * time.Second); !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "a is stopping") {
		t.Fatalf("FreezeRunners = %v, want ErrBusy naming a", err)
	}
	// Refused means thawed: b answers a command again right away.
	b := waitRunner(t, f.orch, "b", StateRunning)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := b.StartCtx(ctx); err != nil {
		t.Errorf("b did not answer after the refused freeze: %v", err)
	}
}

func TestConfigDrift(t *testing.T) {
	f, _, _ := runningFixture(t, "a", "b")
	q, err := f.orch.Quiesce()
	if err != nil {
		t.Fatal(err)
	}
	defer q.Release()

	same := func() *config.Config {
		return &config.Config{
			Globals:  f.cfg.Globals,
			Services: []config.Service{dummyService("a", false), dummyService("b", false)},
		}
	}
	if err := q.ConfigDrift(same()); err != nil {
		t.Errorf("identical config: %v", err)
	}

	cases := map[string]struct {
		edit func(c *config.Config)
		want string
	}{
		"changed": {func(c *config.Config) { c.Services[0].StopSignal = "INT" }, "a.toml changed"},
		"removed": {func(c *config.Config) { c.Services = c.Services[:1] }, "b.toml was removed"},
		"added": {func(c *config.Config) {
			c.Services = append(c.Services, dummyService("c", false))
		}, "c.toml was added"},
		"broken": {func(c *config.Config) {
			c.Services = c.Services[:1]
			c.SkippedFiles = []config.FileError{{File: "b.toml", Err: errors.New("bad toml")}}
		}, "b.toml does not load (bad toml)"},
		"env": {func(c *config.Config) { c.Globals.Env = map[string]string{"K": "v"} }, "[env] changed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := same()
			tc.edit(c)
			if err := q.ConfigDrift(c); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ConfigDrift = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// The reload diff ignores a changed file of a reloadable=false service.
// A takeover would swap its spec underneath it, so drift does not.
func TestConfigDrift_NonReloadableCounts(t *testing.T) {
	no := false
	svc := dummyService("a", false)
	svc.Reloadable = &no
	f := newOrchFixture(t, []config.Service{svc}, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.start(ctx)
	f.nextProcess(2 * time.Second)
	waitRunner(t, f.orch, "a", StateRunning)

	changed := svc
	changed.Command = []string{"y"}
	disk := &config.Config{Globals: f.cfg.Globals, Services: []config.Service{changed}}
	if d := f.orch.computeDiff(disk); len(d.restart) != 0 {
		t.Fatalf("precondition: the reload diff restarts a non-reloadable service")
	}

	var q *Quiesced
	var err error
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if q, err = f.orch.Quiesce(); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	defer q.Release()
	if err := q.ConfigDrift(disk); err == nil || !strings.Contains(err.Error(), "reloadable = false") {
		t.Errorf("ConfigDrift = %v, want the non-reloadable change reported", err)
	}
}

// A takeover restores what it was handed, starts what it was not, and
// supervises the adopted children like its own.
func TestTakeover_RestoresAndStartsTheRest(t *testing.T) {
	f := newOrchFixture(t, []config.Service{
		dummyService("a", false), dummyService("b", false), dummyService("c", false),
	}, "")
	adopted := newFakeProcess(501)
	f.orch.SetTakeover(&Takeover{
		Records: []handover.Runner{
			{File: "a.toml", Name: "a", State: "running", PID: 501, TotalSpawns: 4, Ready: true},
			{File: "b.toml", Name: "b", State: "stopped", StoppedManually: true,
				LastTerminal: handover.Terminal{State: "stopped", Manual: true, Valid: true}},
		},
		Procs: map[InstanceKey]Process{{File: "a.toml"}: adopted},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.start(ctx)

	select {
	case <-f.orch.TakeoverDone():
	case <-time.After(2 * time.Second):
		t.Fatal("TakeoverDone never closed")
	}
	if restored, started := f.orch.TakeoverCounts(); restored != 2 || started != 1 {
		t.Errorf("counts = %d restored, %d started; want 2 and 1", restored, started)
	}

	a := waitRunner(t, f.orch, "a", StateRunning)
	if a.PID() != 501 || a.Snapshot().TotalSpawns != 4 || !a.Snapshot().ReadyPassed {
		t.Errorf("a = pid %d, %+v; want the handed-over instance", a.PID(), a.Snapshot())
	}
	waitRunner(t, f.orch, "b", StateStopped)

	// Exactly one spawn so far, and it is c.
	c := f.nextProcess(2 * time.Second)
	waitRunner(t, f.orch, "c", StateRunning)
	select {
	case p := <-f.procs:
		t.Fatalf("a second process was spawned (pid %d); only c was not handed over", p.PID())
	case <-time.After(50 * time.Millisecond):
	}
	_ = c

	// The adopted child dies: the restart policy applies.
	adopted.pushExit(reaper.ExitInfo{ExitCode: 1})
	waitRunner(t, f.orch, "a", StateBackoff)
	deadline := time.Now().Add(3 * time.Second)
	for a.State() != StateRunning && time.Now().Before(deadline) {
		f.clock.Advance(2 * time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	if a.State() != StateRunning || a.PID() == 501 {
		t.Errorf("a was not respawned: state %s pid %d", a.State(), a.PID())
	}
}

// After a takeover nothing about starting a service may end the
// supervisor: a boot failure that is fatal at boot is only logged.
func TestTakeover_BootFailureIsNotFatal(t *testing.T) {
	f := newOrchFixture(t, []config.Service{dummyService("a", false), dummyService("c", true)}, "")
	f.probesMu.Lock()
	f.probeErr["c"] = errors.New("never ready")
	f.probesMu.Unlock()
	f.cfg.Services[1].Ready.Timeout = config.Duration(50 * time.Millisecond)
	f.cfg.Services[1].Ready.Interval = config.Duration(10 * time.Millisecond)

	f.orch.SetTakeover(&Takeover{
		Records: []handover.Runner{{File: "a.toml", Name: "a", State: "running", PID: 501}},
		Procs:   map[InstanceKey]Process{{File: "a.toml"}: newFakeProcess(501)},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.start(ctx)
	f.nextProcess(2 * time.Second) // c

	select {
	case code := <-f.bootDone:
		t.Fatalf("Run returned %d: a failed start after a takeover ended the supervisor", code)
	case <-time.After(400 * time.Millisecond):
	}
	if a := waitRunner(t, f.orch, "a", StateRunning); a.PID() != 501 {
		t.Errorf("a lost its adopted child")
	}
}

// An auto service is taken over at the size it was handed over at,
// holes included; the scaler evens it out afterwards.
func TestTakeover_AutoServiceKeepsItsReplicaSet(t *testing.T) {
	svc := dummyService("w", false)
	svc.Replicas = config.Replicas{Auto: true, N: 1}
	f := newOrchFixture(t, []config.Service{svc}, "")
	f.orch.SetCurrentSnapshot(resources.Snapshot{CPUCount: 2})
	f.orch.SetTakeover(&Takeover{
		Records: []handover.Runner{
			{File: "w.toml", Index: 0, Name: "w/0", State: "running", PID: 600},
			{File: "w.toml", Index: 2, Name: "w/2", State: "running", PID: 602},
		},
		Procs: map[InstanceKey]Process{
			{File: "w.toml", Index: 0}: newFakeProcess(600),
			{File: "w.toml", Index: 2}: newFakeProcess(602),
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.start(ctx)
	<-f.orch.TakeoverDone()

	if r := waitRunner(t, f.orch, "w/0", StateRunning); r.PID() != 600 {
		t.Errorf("w/0 pid %d, want 600", r.PID())
	}
	if r := waitRunner(t, f.orch, "w/2", StateRunning); r.PID() != 602 {
		t.Errorf("w/2 pid %d, want 602", r.PID())
	}
	if n := len(f.orch.snapshotRunners()); n != 2 {
		t.Errorf("%d runners, want the two that were handed over", n)
	}
	select {
	case p := <-f.procs:
		t.Errorf("spawned pid %d; nothing was missing", p.PID())
	case <-time.After(100 * time.Millisecond):
	}
}

// While an upgrade holds the supervisor, verbs that change something
// are turned away; looking is still allowed.
func TestControl_RefusesStateChangesWhileQuiesced(t *testing.T) {
	f, _, _ := runningFixture(t, "a")
	s := NewControlServer(f.orch, nil, testLog())
	q, err := f.orch.Quiesce()
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"start", "stop", "restart", "update", "reload", "signal"} {
		resp := s.dispatch(context.Background(), &ctlproto.Request{Verb: verb, Args: []string{"a"}})
		if resp.Code == 0 || !strings.Contains(resp.Msg, "upgrade is in progress") {
			t.Errorf("%s while quiesced: %d %q, want the upgrade refusal", verb, resp.Code, resp.Msg)
		}
	}
	if resp := s.dispatch(context.Background(), &ctlproto.Request{Verb: "status"}); resp.Code != 0 {
		t.Errorf("status while quiesced: %d %q", resp.Code, resp.Msg)
	}
	q.Release()
	if resp := s.dispatch(context.Background(), &ctlproto.Request{Verb: "start", Args: []string{"a"}}); resp.Code != 0 {
		t.Errorf("start after Release: %d %q", resp.Code, resp.Msg)
	}
}

// The upgrade verb reaches the installed function with the path and a
// duplicate of the client's connection, and what the function returns
// is what the client reads. (When an upgrade goes through, the function
// never returns and the next image answers on that duplicate.)
func TestControl_UpgradeVerb(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "zpu")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s")

	o := &Orchestrator{log: testLog(), cfg: minimalCfg()}
	s := NewControlServer(o, nil, testLog())
	ask := func(line string) *ctlproto.Response {
		t.Helper()
		conn, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
		resp, err := ctlproto.NewConn(conn).ReadResponse()
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Bind(sock); err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(ctx) }()

	// Nothing installed: the verb exists and says so.
	if resp := ask("upgrade"); resp.Code == 0 || !strings.Contains(resp.Msg, "not available") {
		t.Errorf("upgrade without a handler: %d %q", resp.Code, resp.Msg)
	}

	type seen struct {
		path     string
		hasReply bool
	}
	got := make(chan seen, 4)
	s.SetUpgradeFunc(func(_ context.Context, req UpgradeRequest) *ctlproto.Response {
		sn := seen{path: req.Path, hasReply: req.Reply != nil}
		if req.Reply != nil {
			// A different descriptor for the same connection.
			if _, err := req.Reply.Stat(); err != nil {
				sn.hasReply = false
			}
		}
		got <- sn
		return &ctlproto.Response{Code: 1, Msg: "upgrade refused: for the test"}
	})
	if resp := ask("upgrade /opt/zpinit"); resp.Code != 1 || resp.Msg != "upgrade refused: for the test" {
		t.Errorf("response = %d %q, want the function's", resp.Code, resp.Msg)
	}
	if sn := <-got; sn.path != "/opt/zpinit" || !sn.hasReply {
		t.Errorf("request = %+v, want the path and a reply descriptor", sn)
	}
	if resp := ask("upgrade"); resp.Code != 1 {
		t.Errorf("response = %d %q", resp.Code, resp.Msg)
	}
	if sn := <-got; sn.path != "" {
		t.Errorf("path = %q for a bare upgrade, want empty", sn.path)
	}
	if resp := ask("upgrade a b"); resp.Code == 0 || !strings.Contains(resp.Msg, "usage") {
		t.Errorf("two arguments: %d %q", resp.Code, resp.Msg)
	}
}

// The next image serves the socket the previous one bound, by
// descriptor: nothing is bound again, the socket file is the same one,
// and a client that connected in between is served, not refused.
func TestControl_AdoptListener(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "zpa")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s")

	old := NewControlServer(&Orchestrator{log: testLog(), cfg: minimalCfg()}, nil, testLog())
	if _, err := old.ListenerFile(); err == nil {
		t.Error("ListenerFile before Bind returned a file")
	}
	if err := old.Bind(sock); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	f, err := old.ListenerFile()
	if err != nil {
		t.Fatal(err)
	}
	// What execve does to the old image: its own descriptor is gone,
	// only the passed one remains. The unix listener must not take the
	// socket file with it, so drop it without closing.
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	// A client arrives while nobody is accepting.
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("connect while between images: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("help\n")); err != nil {
		t.Fatal(err)
	}

	nu := NewControlServer(&Orchestrator{log: testLog(), cfg: minimalCfg()}, nil, testLog())
	if err := nu.AdoptListener(fd); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = nu.Serve(ctx) }()

	resp, err := ctlproto.NewConn(conn).ReadResponse()
	if err != nil || resp.Code != 0 || len(resp.Body) == 0 {
		t.Fatalf("the waiting client got %+v, %v; want the help", resp, err)
	}
	after, err := os.Stat(sock)
	if err != nil || !os.SameFile(before, after) {
		t.Errorf("the socket file was replaced (%v); adoption must not bind", err)
	}

	if err := nu.AdoptListener(987654); err == nil {
		t.Error("adopted a descriptor that is not open")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	// AdoptListener closes what it is given, so give it its own copy.
	pfd, err := syscall.Dup(int(r.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if err := nu.AdoptListener(pfd); err == nil {
		t.Error("adopted a pipe as a control socket")
	}
}

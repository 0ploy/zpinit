// Package reaper centralizes wait(2) for the supervisor.
//
// As PID 1 zpinit must reap every child, including orphans reparented
// to us from anywhere in the container after a double-fork. Following
// the tini pattern there is exactly one syscall site (Reap), and
// per-process cmd.Wait is never used — that would race against this
// loop and lose exit codes when the kernel decided which caller to
// satisfy first.
//
// Service goroutines learn about their child's exit via a tracked
// channel registered atomically with cmd.Start (see SpawnTracked).
// Untracked reaps are logged as orphans.
package reaper

import (
	"errors"
	"log/slog"
	"os"
	"sync"
	"syscall"
	"time"
)

// ExitInfo describes how a tracked child terminated. Either Signaled
// is true (and Signal is the killing signal), or ExitCode is the
// process exit status.
type ExitInfo struct {
	PID      int
	ExitCode int
	Signal   syscall.Signal
	Signaled bool
	// OOMKilled: the kernel's OOM killer sent the SIGKILL. Only ever
	// set with an OOM detector installed (machine mode).
	OOMKilled bool
}

// OOMDetector attributes SIGKILL deaths to the kernel's OOM killer.
// Now is the detector's clock, sampled before each spawn; Killed
// reports, per candidate, whether it was OOM-killed at or after its
// Since. It takes a batch so one look at the kernel log covers every
// SIGKILL a Reap drained (a stop deadline SIGKILLs many at once).
type OOMDetector interface {
	Now() time.Duration
	Killed(cands []OOMCandidate) []bool
}

// OOMCandidate is a tracked child that died of SIGKILL.
type OOMCandidate struct {
	PID   int
	Since time.Duration
}

type tracking struct {
	ch    chan<- ExitInfo
	start time.Duration // detector clock at spawn; zero without one
}

type Reaper struct {
	log *slog.Logger
	oom OOMDetector // nil: no OOM attribution

	mu      sync.Mutex
	tracked map[int]tracking
	paused  bool // SpawnTracked refuses; see SetPaused
}

func New(log *slog.Logger) *Reaper {
	if log == nil {
		log = slog.Default()
	}
	return &Reaper{
		log:     log,
		tracked: make(map[int]tracking),
	}
}

// SetOOMDetector enables OOM attribution for tracked children. Call it
// before the first spawn; it is not synchronised with Reap.
func (r *Reaper) SetOOMDetector(d OOMDetector) { r.oom = d }

// SpawnTracked invokes spawn while holding the reaper's lock, then
// registers the resulting PID for exit notification. Holding the lock
// across cmd.Start closes the "Spawn-then-Track" race: if SIGCHLD
// arrives during spawn, Reap blocks on the same lock until tracking is
// recorded, after which the dispatch path finds the channel and sends
// ExitInfo on it. Without this, a fast-dying child could be reaped and
// logged as an orphan before the supervisor knew it was tracking it.
//
// spawn must call cmd.Start() (or otherwise create a child process) and
// return the *os.Process for it.
func (r *Reaper) SpawnTracked(spawn func() (*os.Process, error)) (*os.Process, <-chan ExitInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.paused {
		return nil, nil, ErrPaused
	}

	var start time.Duration
	if r.oom != nil {
		start = r.oom.Now()
	}
	proc, err := spawn()
	if err != nil {
		return nil, nil, err
	}
	ch := make(chan ExitInfo, 1)
	r.tracked[proc.Pid] = tracking{ch: ch, start: start}
	return proc, ch, nil
}

// ErrPaused is returned by SpawnTracked while spawning is paused.
var ErrPaused = errors.New("spawning is paused")

// SetPaused turns spawning through this reaper off or on. An in-place
// upgrade pauses it for the moment between taking the list of children
// and replacing the process image: a child started in that window would
// be in nobody's list. It waits for a spawn already under way.
func (r *Reaper) SetPaused(on bool) {
	r.mu.Lock()
	r.paused = on
	r.mu.Unlock()
}

// Adopt registers a child this process did not start through
// SpawnTracked: one inherited across an in-place upgrade, where the
// previous image started it and this one reaps it. It must be called
// before the first Reap, otherwise a child that is already a zombie is
// reaped as an orphan and its exit status is gone.
//
// A PID that is not a child of this process is never adopted: its
// channel reports it gone at once, with exit code 255. Signalling a
// stranger's process group on the word of a stale list would be worse
// than restarting a service that did not need it.
func (r *Reaper) Adopt(pid int) <-chan ExitInfo {
	ch := make(chan ExitInfo, 1)
	if !isOwnChild(pid) {
		r.log.Error("adopt: not a child of this process; treating it as exited", "pid", pid)
		ch <- ExitInfo{PID: pid, ExitCode: 255}
		close(ch)
		return ch
	}
	var start time.Duration
	if r.oom != nil {
		start = r.oom.Now()
	}
	r.mu.Lock()
	r.tracked[pid] = tracking{ch: ch, start: start}
	r.mu.Unlock()
	return ch
}

// Tracked returns the PIDs currently registered for exit notification.
func (r *Reaper) Tracked() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int, 0, len(r.tracked))
	for pid := range r.tracked {
		out = append(out, pid)
	}
	return out
}

// Untrack removes a PID from tracking. A subsequent reap of that PID
// will be logged as an orphan instead of dispatched. Use this when
// abandoning interest in a child (e.g. after deciding to SIGKILL and
// move on).
func (r *Reaper) Untrack(pid int) {
	r.mu.Lock()
	delete(r.tracked, pid)
	r.mu.Unlock()
}

// Reap drains all currently-zombified children. Should be called on
// every SIGCHLD: one SIGCHLD can mean N dead children, so the loop is
// essential. Safe to call when no zombies are present.
//
// Tracked PIDs receive their ExitInfo on the channel returned from
// SpawnTracked; untracked ones (true orphans, or PIDs explicitly
// Untracked) are logged.
func (r *Reaper) Reap() {
	var pending []pendingOOM
	defer func() {
		if len(pending) > 0 {
			go r.attributeOOM(pending)
		}
	}()
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if err != nil {
			if errors.Is(err, syscall.ECHILD) {
				return
			}
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			r.log.Error("wait4 failed", "err", err)
			return
		}
		if pid == 0 {
			return
		}

		info := ExitInfo{PID: pid}
		switch {
		case ws.Exited():
			info.ExitCode = ws.ExitStatus()
		case ws.Signaled():
			info.Signaled = true
			info.Signal = ws.Signal()
		}

		r.mu.Lock()
		t, tracked := r.tracked[pid]
		if tracked {
			delete(r.tracked, pid)
		}
		r.mu.Unlock()

		if tracked {
			if r.oom != nil && info.Signaled && info.Signal == syscall.SIGKILL {
				// Attributed off this loop: reading the kernel log
				// (and its retry) must not hold up reaping the rest.
				pending = append(pending, pendingOOM{t, info})
				continue
			}
			t.ch <- info
			close(t.ch)
			continue
		}
		if info.Signaled {
			r.log.Info("reaped orphan", "pid", pid, "signal", info.Signal.String())
		} else {
			r.log.Info("reaped orphan", "pid", pid, "code", info.ExitCode)
		}
	}
}

type pendingOOM struct {
	t    tracking
	info ExitInfo
}

// attributeOOM asks the detector about one Reap's SIGKILL deaths and
// delivers their ExitInfo. Each channel has a one-slot buffer, so the
// sends never block, also after the reap loop stopped.
func (r *Reaper) attributeOOM(pending []pendingOOM) {
	cands := make([]OOMCandidate, len(pending))
	for i, p := range pending {
		cands[i] = OOMCandidate{PID: p.info.PID, Since: p.t.start}
	}
	killed := r.oom.Killed(cands)
	for i, p := range pending {
		p.info.OOMKilled = i < len(killed) && killed[i]
		p.t.ch <- p.info
		close(p.t.ch)
	}
}

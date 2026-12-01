// Package service spawns one supervised process with the right
// SysProcAttr (own process group, parent-death signal on Linux),
// optional uid/gid credentials, and stdout/stderr destinations.
//
// Spawn registers the child with the centralized reaper atomically;
// the resulting Process exposes an Exit channel that fires once with
// the ExitInfo when the kernel reaps the child. Phase 4 wraps this
// in per-service goroutines with restart logic.
package service

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/reaper"
)

type Process struct {
	Name      string
	PID       int
	StartedAt time.Time
	Exit      <-chan reaper.ExitInfo
	// Pdeathsig records whether the child was started with the
	// parent-death SIGKILL armed. Such a child does not survive an
	// in-place upgrade (see armPdeathsig).
	Pdeathsig bool
}

// selfIsInit is whether zpinit is PID 1 of its PID namespace. A
// variable so tests can pretend.
var selfIsInit = os.Getpid() == 1

// armPdeathsig decides whether a child gets the parent-death SIGKILL.
// A service can opt out; a zpinit that is PID 1 never arms it. There
// the kernel already does the job, and does it better: when PID 1 of a
// PID namespace dies, every process in the namespace is killed, not
// just the direct children. What the per-child signal adds on top is
// only harm: it fires when the spawning thread ends, which is what an
// in-place upgrade's execve does to every thread but one, so it would
// kill services across an upgrade that zpinit itself survives.
func armPdeathsig(wanted bool) bool {
	return wanted && !selfIsInit
}

// Adopt wraps a child that an earlier zpinit image started and this
// one inherited across an in-place upgrade. It registers the PID with
// the reaper, so it must run before the reap loop starts.
func Adopt(name string, pid int, startedAt time.Time, r *reaper.Reaper) *Process {
	return &Process{
		Name:      name,
		PID:       pid,
		StartedAt: startedAt,
		Exit:      r.Adopt(pid),
	}
}

// Spawn starts cfg's command with the merged environment and registers
// it with the reaper. Returns once the process is running (or the start
// syscall has failed); the caller should select on Process.Exit to learn
// when the process dies.
func Spawn(cfg config.Service, baseEnv []string, r *reaper.Reaper, log *slog.Logger) (*Process, error) {
	if len(cfg.Command) == 0 {
		return nil, errors.New("empty command")
	}

	cred, err := Credential(cfg.User, cfg.Group)
	if err != nil {
		return nil, fmt.Errorf("credentials: %w", err)
	}

	stdoutFile, stdoutTarget, err := openLogTarget(cfg.Log.Stdout, os.Stdout)
	if err != nil {
		return nil, fmt.Errorf("stdout: %w", err)
	}
	// stderr = "stdout" shares stdout's open file (or the container's
	// stdout), so both streams interleave in write order.
	var stderrFile, stderrTarget *os.File
	if cfg.Log.Stderr == config.LogStdout {
		stderrTarget = stdoutTarget
	} else {
		stderrFile, stderrTarget, err = openLogTarget(cfg.Log.Stderr, os.Stderr)
		if err != nil {
			closeFile(stdoutFile)
			return nil, fmt.Errorf("stderr: %w", err)
		}
	}

	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...)
	cmd.Dir = cfg.Cwd
	cmd.Env = MergeEnv(baseEnv, cfg.Env)
	cmd.Stdout = stdoutTarget
	cmd.Stderr = stderrTarget
	pdeathsig := armPdeathsig(cfg.WantsPdeathsig())
	cmd.SysProcAttr = baseSysProcAttr(pdeathsig)
	if cred != nil {
		cmd.SysProcAttr.Credential = cred
	}

	proc, exitCh, spawnErr := r.SpawnTracked(func() (*os.Process, error) {
		if err := Start(cmd); err != nil {
			return nil, err
		}
		return cmd.Process, nil
	})

	// We always close the parent's copies — the kernel duplicated the
	// fds for the child during fork+exec and the child's are independent.
	closeFile(stdoutFile)
	closeFile(stderrFile)

	if spawnErr != nil {
		return nil, fmt.Errorf("start: %w", spawnErr)
	}

	// Defensive: any future error between here and successful return
	// must Untrack the PID, otherwise the reaper map keeps the entry
	// (and its 1-buffered channel) alive until the OS eventually
	// delivers SIGCHLD. The release at the end of the happy path
	// hands ownership of the channel to the returned Process, which
	// the supervisor consumes — so the bookkeeping is balanced.
	released := false
	defer func() {
		if !released {
			r.Untrack(proc.Pid)
		}
	}()

	log.Info("spawned", "service", cfg.Name, "pid", proc.Pid, "cmd", cfg.Command)

	released = true
	return &Process{
		Name:      cfg.Name,
		PID:       proc.Pid,
		StartedAt: time.Now(),
		Exit:      exitCh,
		Pdeathsig: pdeathsig,
	}, nil
}

// SignalGroup sends sig to the entire process group, reaching forks
// and double-forks of the service (e.g. php-fpm workers).
func (p *Process) SignalGroup(sig syscall.Signal) error {
	return syscall.Kill(-p.PID, sig)
}

// SpawnOneShot runs a transient command that belongs to svc (its
// reload_command) under the centralized reaper and returns a channel
// that fires with the ExitInfo once the kernel reaps the child. The
// caller is expected to read from the channel exactly once.
//
// The command runs as the service does: svc's user, group and cwd. A
// reload command that ran as zpinit (root) on behalf of a service with
// `user` set left root-owned files the service could not write.
// Stdout/stderr inherit zpinit's own; the operator sees the output in
// the supervisor log.
//
// Unlike Spawn this does not create a long-lived Process record
// because there is no per-service state machine to drive; the
// caller drives it directly.
func SpawnOneShot(name string, svc config.Service, command, env []string, r *reaper.Reaper, log *slog.Logger) (int, <-chan reaper.ExitInfo, error) {
	if len(command) == 0 {
		return 0, nil, errors.New("empty command")
	}
	cred, err := Credential(svc.User, svc.Group)
	if err != nil {
		return 0, nil, fmt.Errorf("credentials: %w", err)
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = svc.Cwd
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = baseSysProcAttr(armPdeathsig(true))
	cmd.SysProcAttr.Credential = cred

	proc, exitCh, err := r.SpawnTracked(func() (*os.Process, error) {
		if err := Start(cmd); err != nil {
			return nil, err
		}
		return cmd.Process, nil
	})
	if err != nil {
		return 0, nil, fmt.Errorf("start: %w", err)
	}
	log.Info("one-shot spawned", "service", name, "pid", proc.Pid, "cmd", command)
	return proc.Pid, exitCh, nil
}

// Credential resolves a service's `user` / `group` the way every other
// child of zpinit is resolved (ResolveIdentity: the wrap CMD, exec
// sessions): the user's supplementary groups from /etc/group, and a
// numeric uid with no passwd entry runs with gid 0. Neither set means
// nil: the child inherits zpinit's identity. A child given a non-nil
// result must be started with Start.
func Credential(userStr, groupStr string) (*syscall.Credential, error) {
	if userStr == "" && groupStr == "" {
		return nil, nil
	}
	if strings.Contains(userStr, ":") {
		return nil, fmt.Errorf("user %q: contains ':'; set the group with `group`", userStr)
	}
	spec := userStr
	if groupStr != "" {
		spec += ":" + groupStr
	}
	id, err := ResolveIdentity(spec)
	if err != nil {
		return nil, err
	}
	return id.Cred, nil
}

func lookupUser(s string) (*user.User, error) {
	if isNumeric(s) {
		return user.LookupId(s)
	}
	return user.Lookup(s)
}

func lookupGroup(s string) (*user.Group, error) {
	if isNumeric(s) {
		return user.LookupGroupId(s)
	}
	return user.LookupGroup(s)
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// openLogTarget interprets a [log].stdout/stderr value:
//
//	"" or "inherit" -> use inheritFrom (typically os.Stdout/os.Stderr)
//	absolute path   -> open with O_APPEND|O_CREATE|O_WRONLY|O_NOFOLLOW, mode 0o644
//
// O_NOFOLLOW rejects the open if the *final* path component is a
// symlink. Without it, an attacker (or careless config) that put a
// symlink at the configured log path would have zpinit append the
// service's stdout to the symlink target — which could be any file
// the daemon's UID can write. Symlinked parent directories are still
// followed normally; only the leaf is protected, matching standard
// log-writer hardening.
//
// The parent directory of the log path is created with MkdirAll
// (mode 0o755) before the open. zpinit only ever mkdirs paths the
// operator explicitly named in [log], and the symlink-leaf check
// happens unchanged on the OpenFile call below, so the security
// guarantee is preserved. This removes the per-image
// `entrypoint.d/00-mklogdir.sh` boilerplate.
//
// Returns (file, target). The caller passes target to cmd.Stdout/Stderr
// and must Close file (if non-nil) after Start; the kernel duplicates
// fds for the child so the parent's copy is no longer needed.
func openLogTarget(spec string, inheritFrom *os.File) (*os.File, *os.File, error) {
	if spec == "" || spec == "inherit" {
		return nil, inheritFrom, nil
	}
	if !filepath.IsAbs(spec) {
		return nil, nil, fmt.Errorf("log path must be absolute: %s", spec)
	}
	if err := os.MkdirAll(filepath.Dir(spec), 0o755); err != nil {
		return nil, nil, fmt.Errorf("create log dir: %w", err)
	}
	f, err := os.OpenFile(spec, os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return nil, nil, err
	}
	return f, f, nil
}

func closeFile(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}

// MergeEnv returns base env with [env] overrides applied. New entries
// are appended; existing keys are replaced in place. Used at spawn
// time and by the supervisor for readiness probes.
func MergeEnv(base []string, override map[string]string) []string {
	if len(override) == 0 {
		return base
	}
	seen := make(map[string]bool, len(override))
	out := make([]string, 0, len(base)+len(override))
	for _, e := range base {
		if i := strings.IndexByte(e, '='); i > 0 {
			k := e[:i]
			if v, ok := override[k]; ok {
				out = append(out, k+"="+v)
				seen[k] = true
				continue
			}
		}
		out = append(out, e)
	}
	// Keys absent from base are appended in sorted order. Map iteration
	// is randomised, so without this a service's env slice differs run
	// to run: `zpinit --plan` output is not reproducible and any future
	// env diffing is noisy for no reason. The order of entries already
	// present in base is preserved untouched.
	extra := make([]string, 0, len(override))
	for k := range override {
		if !seen[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		out = append(out, k+"="+override[k])
	}
	return out
}

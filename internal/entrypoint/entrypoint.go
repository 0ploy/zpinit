// Package entrypoint runs the /etc/zpinit/entrypoint.d/* phase: a
// sequential series of executable scripts that prepare the container
// before either supervising services or exec'ing a wrapped CMD.
//
// Scripts may export environment to subsequent steps by appending
// KEY=value lines to an env file (typically /run/zpinit/env). The runner
// removes a file left by a previous boot, re-reads the file before each
// script and once more after the last, and returns the accumulated env
// to the caller.
package entrypoint

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

type OnFailure string

const (
	Fail     OnFailure = "fail"
	Continue OnFailure = "continue"
)

// scriptReapGiveUp bounds how long runOne waits for cmd.Wait to return
// after SIGKILL has been issued on a timed-out or canceled script. If
// the child is pinned in uninterruptible kernel sleep (D state), the
// kernel will not deliver SIGKILL until the syscall completes, which
// can be arbitrarily long; without this bound, the entrypoint phase
// would block boot indefinitely with no higher-level timeout to bail
// it out (the centralized reaper is not yet running). The buffered
// (cap=1) done channel absorbs the eventual cmd.Wait result, so
// abandoning the wait does not lose memory beyond one leaked
// goroutine.
const scriptReapGiveUp = 5 * time.Second

type Config struct {
	Dir           string        // entrypoint.d directory
	OnFailure     OnFailure     // fail | continue (default: fail)
	ScriptTimeout time.Duration // 0 disables; default applied by caller
	KillGrace     time.Duration // SIGTERM-to-SIGKILL grace on timeout (default 5s)
	EnvFile       string        // path scripts write KEY=value to (e.g. /run/zpinit/env)
	// KeepEnvFile leaves an existing env file in place instead of
	// removing it before the first script. Machine mode sets it: there
	// the file is handed over fresh on every boot by whatever exec'd
	// zpinit (docs/machine-mode.md), so it is not a leftover.
	KeepEnvFile bool
	// InitialEnv is the starting env that scripts inherit and that the
	// returned env layers on top of. nil falls back to os.Environ() for
	// backwards-compat (and tests). Production callers compose
	// container env + globals.Env here so scripts see the merged map.
	InitialEnv map[string]string
	Logger     *slog.Logger
}

// Run executes entrypoint.d/* sequentially. Returns the accumulated env
// (container env merged with everything written to EnvFile) suitable for
// passing to exec'd CMD or supervised services.
func Run(ctx context.Context, cfg Config) (map[string]string, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.OnFailure == "" {
		cfg.OnFailure = Fail
	}
	if cfg.KillGrace <= 0 {
		cfg.KillGrace = 5 * time.Second
	}

	if cfg.EnvFile != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.EnvFile), 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			cfg.Logger.Warn("could not ensure env file directory; env propagation may not work", "path", cfg.EnvFile, "err", err)
		}
		// Every boot starts without an env file, as the first one did.
		// A container's filesystem survives a restart of that container
		// (docker restart, a restart policy), and the file is read before
		// the first script runs: a variable a script wrote only under
		// some condition stayed set for good, and PATH=/x:$PATH grew by
		// one entry per restart.
		if !cfg.KeepEnvFile {
			if err := os.Remove(cfg.EnvFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
				cfg.Logger.Warn("could not remove the previous boot's env file; its values will be applied again", "path", cfg.EnvFile, "err", err)
			}
		}
	}

	scripts, err := listScripts(cfg.Dir)
	if err != nil {
		return nil, err
	}

	var env map[string]string
	if cfg.InitialEnv != nil {
		env = make(map[string]string, len(cfg.InitialEnv))
		for k, v := range cfg.InitialEnv {
			env[k] = v
		}
	} else {
		env = MapFromEnviron(os.Environ())
	}

	for _, path := range scripts {
		// Cancellation (docker stop during provisioning) aborts the
		// whole sequence. Without this check, each remaining script
		// would be started and immediately signaled, burning up to
		// KillGrace apiece of the runtime's kill grace, and a
		// TERM-trapping script exiting 0 would let the boot continue
		// in a container that was told to stop.
		if ctx.Err() != nil {
			return nil, fmt.Errorf("entrypoint.d aborted: %w", ctx.Err())
		}

		if err := mergeEnvFile(env, cfg.EnvFile, cfg.Logger); err != nil {
			return nil, fmt.Errorf("read env file: %w", err)
		}

		name := filepath.Base(path)
		fmt.Fprintln(os.Stderr, "[zpinit] entrypoint.d:", name)

		if err := runOne(ctx, cfg, path, sliceFromEnviron(env)); err != nil {
			// on_failure = "continue" covers script failures, not
			// cancellation: an operator's continue policy must not
			// override a stop request.
			if ctx.Err() != nil {
				return nil, fmt.Errorf("entrypoint.d/%s: %w", name, err)
			}
			if cfg.OnFailure == Continue {
				cfg.Logger.Warn("entrypoint.d script failed; continuing", "name", name, "err", err)
				fmt.Fprintf(os.Stderr, "[zpinit] entrypoint.d: %s failed: %v (continuing)\n", name, err)
				continue
			}
			fmt.Fprintf(os.Stderr, "[zpinit] entrypoint.d: %s failed: %v\n", name, err)
			return nil, fmt.Errorf("entrypoint.d/%s: %w", name, err)
		}
	}

	if err := mergeEnvFile(env, cfg.EnvFile, cfg.Logger); err != nil {
		return nil, fmt.Errorf("read env file (final): %w", err)
	}
	return env, nil
}

// Entry is one entrypoint.d file that survived the run-parts filtering
// (dotfiles and *.disabled dropped). Executable reports whether the
// file has any execute bit set: Run executes only the executable ones,
// while --check-config and --plan surface the non-executable ones so
// operators notice a forgotten chmod.
type Entry struct {
	Name       string // basename, e.g. "10_migrate.sh"
	Path       string // dir/name
	Executable bool
}

// ScanDir lists a directory's entrypoint.d entries in run order (sorted
// by name), applying the hidden/.disabled skip. A missing directory is
// not an error (returns nil, nil). It is the single home for the
// run-parts filtering rule shared by the runtime (listScripts),
// --check-config (config.scanEntrypoint), and --plan
// (listEntrypointScripts) so the three can never disagree on which
// files would run.
func ScanDir(dir string) ([]Entry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	var out []Entry
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasPrefix(n, ".") || strings.HasSuffix(n, ".disabled") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{
			Name:       n,
			Path:       filepath.Join(dir, n),
			Executable: info.Mode()&0o111 != 0,
		})
	}
	// Names share the same dir, so name order == path order.
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func listScripts(dir string) ([]string, error) {
	entries, err := ScanDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		// run-parts(8) convention: silently skip non-executable files.
		// --check-config emits a warning so users notice.
		if e.Executable {
			out = append(out, e.Path)
		}
	}
	return out, nil
}

func runOne(ctx context.Context, cfg Config, path string, env []string) error {
	cmd := exec.Command(path)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = nil
	cmd.Env = env
	// Setpgid puts the script in its own process group so SIGTERM/SIGKILL
	// reaches grandchildren too. Without this, a script that forks
	// (e.g. wraps `composer install`) would leave its children running
	// after timeout/cancel — they get reparented to PID 1 (us) and
	// continue to consume resources into the supervise phase.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	// The child is a new process-group leader (Setpgid above with no
	// explicit Pgid), so its PID equals its PGID. Negating it in the
	// Kill calls below signals the whole group, reaching forked
	// grandchildren. Named `pid` to avoid implying a separately-derived
	// pgid; it would be wrong if anyone later set an explicit Pgid.
	pid := cmd.Process.Pid

	// cmd.Wait() runs in its own goroutine. If the kernel can't deliver
	// SIGKILL (process pinned in uninterruptible sleep — e.g. wedged
	// NFS), Wait blocks forever and this goroutine leaks. Buffered chan
	// (cap 1) so the eventual send succeeds even if no one reads.
	// Acceptable: entrypoint runs once at boot before the centralized
	// reaper exists, so we can't route through SpawnTracked here.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var timeoutCh <-chan time.Time
	if cfg.ScriptTimeout > 0 {
		t := time.NewTimer(cfg.ScriptTimeout)
		defer t.Stop()
		timeoutCh = t.C
	}

	// cause records WHY the script was signaled. Once the timeout or
	// cancel branch is entered, the script's own exit status must not
	// convert the outcome back into success: a script that traps TERM
	// and exits 0 would otherwise mask the timeout (on_failure = "fail"
	// never fires) or the cancellation (the boot keeps going in a
	// container that was told to stop).
	var cause error
	select {
	case err := <-done:
		return err
	case <-timeoutCh:
		cfg.Logger.Warn("entrypoint script timed out", "name", filepath.Base(path), "timeout", cfg.ScriptTimeout)
		cause = fmt.Errorf("script exceeded timeout %s", cfg.ScriptTimeout)
	case <-ctx.Done():
		cause = fmt.Errorf("canceled: %w", ctx.Err())
	}
	// PID-reuse guard: the script may have exited between the select
	// decision above and this signal; its Wait-reaped PGID could be
	// recycled. Consume the buffered result instead of signaling.
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%w (script exit: %v)", cause, err)
		}
		return cause
	default:
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)

	graceTimer := time.NewTimer(cfg.KillGrace)
	defer graceTimer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%w (script exit: %v)", cause, err)
		}
		return cause
	case <-graceTimer.C:
		// Same PID-reuse guard before the escalation.
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("%w (script exit: %v)", cause, err)
			}
			return cause
		default:
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-done:
		case <-time.After(scriptReapGiveUp):
			cfg.Logger.Error("script reap timed out; abandoning child",
				"name", filepath.Base(path), "pgid", pid, "give_up", scriptReapGiveUp)
		}
		return fmt.Errorf("%w; script killed after grace period", cause)
	}
}

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// maxEnvLine is the longest env-file line mergeEnvFile reads. The
// scanner's default of 64 KiB is below what the kernel accepts for one
// variable (128 KiB with 4 KiB pages), so a certificate bundle or JSON
// blob that execve would have taken failed the boot here instead.
const maxEnvLine = 1 << 20

// mergeEnvFile applies KEY=value lines from path into env. Empty lines and
// lines starting with # are ignored. Malformed lines are logged at warn
// level and skipped, never fatal, since a typo'd line shouldn't abort
// the boot. The one exception is a line longer than maxEnvLine, which
// is an error: the scanner cannot resume after it, and silently
// dropping the rest of the file would be worse.
func mergeEnvFile(env map[string]string, path string, log *slog.Logger) error {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, bufio.MaxScanTokenSize), maxEnvLine)
	lineno := 0
	for scanner.Scan() {
		lineno++
		raw := strings.TrimRight(scanner.Text(), "\r")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		i := strings.IndexByte(raw, '=')
		if i <= 0 {
			log.Warn("malformed env line; skipping", "file", path, "line", lineno, "content", raw)
			continue
		}
		key := raw[:i]
		if !envKeyPattern.MatchString(key) {
			log.Warn("invalid env key; skipping", "file", path, "line", lineno, "key", key)
			continue
		}
		env[key] = raw[i+1:]
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		return fmt.Errorf("%s line %d: longer than %d bytes", path, lineno+1, maxEnvLine)
	}
	return scanner.Err()
}

// MapFromEnviron parses an `os.Environ()`-style slice into a key→value
// map. Entries without `=`, or with `=` in column 0, are skipped.
// Exported so cmd/zpinit can share one implementation rather than
// reinventing it.
func MapFromEnviron(envv []string) map[string]string {
	m := make(map[string]string, len(envv))
	for _, e := range envv {
		if i := strings.IndexByte(e, '='); i > 0 {
			m[e[:i]] = e[i+1:]
		}
	}
	return m
}

// SliceFromEnviron converts a key→value map to KEY=value form for exec.Env
// or syscall.Exec. Exported because callers (e.g. the wrap-mode dispatch)
// need it after Run returns the merged env.
func SliceFromEnviron(m map[string]string) []string {
	return sliceFromEnviron(m)
}

func sliceFromEnviron(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

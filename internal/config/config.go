// Package config loads and validates zpinit configuration: a globals file
// (zpinit.toml) plus a directory of service files (services/*.toml).
//
// All defaults are applied during Load; downstream code can rely on the
// returned struct having concrete values for every field.
package config

import "time"

type Restart string

const (
	RestartAlways    Restart = "always"
	RestartOnFailure Restart = "on-failure"
	RestartNever     Restart = "never"
)

type EntrypointOnFailure string

const (
	EntrypointFail     EntrypointOnFailure = "fail"
	EntrypointContinue EntrypointOnFailure = "continue"
)

type ReadyOnTimeout string

const (
	ReadyFail     ReadyOnTimeout = "fail"
	ReadyContinue ReadyOnTimeout = "continue"
)

// OnBootFailure decides what a service failing its initial boot does to
// the container. "fail" (the default) aborts PID 1 so an orchestrator
// sees a container that cannot start; "continue" logs and carries on
// supervising, which is what a dev container wants when operators need
// `docker exec` to survive a broken app.
type OnBootFailure string

const (
	BootFail     OnBootFailure = "fail"
	BootContinue OnBootFailure = "continue"
)

type Globals struct {
	EntrypointOnFailure     EntrypointOnFailure `toml:"entrypoint_on_failure"`
	EntrypointScriptTimeout Duration            `toml:"entrypoint_script_timeout"`
	BootTimeout             Duration            `toml:"boot_timeout"`
	DefaultStopSignal       string              `toml:"default_stop_signal"`
	DefaultStopTimeout      Duration            `toml:"default_stop_timeout"`
	ExitCodeFrom            string              `toml:"exit_code_from"`
	ControlSocket           string              `toml:"control_socket"`
	// Env is the fleet-wide default env map for this image. Lowest
	// precedence: container env (Dockerfile ENV, docker run -e) and
	// entrypoint.d-set vars both override it. Visible to the wrap-mode
	// CMD and to supervise-mode services, but NOT to docker exec, since
	// it travels via the syscall.Exec / spawn env path rather than the
	// container's stored config.
	Env map[string]string `toml:"env"`
	// Resources holds operator-configured reservations and (later)
	// autoscaler tuning. All fields default to zero; an absent
	// [resources] block is identical to all defaults.
	Resources Resources `toml:"resources"`
	// Log holds the fleet-wide log destination and rotation defaults.
	Log LogDefaults `toml:"log"`
}

// Resources is the [resources] section of zpinit.toml. ReserveCPU is
// subtracted from the detected CPU budget before children see
// ZPINIT_CPU_COUNT / ZPINIT_CPU_QUOTA; ReserveMemory is subtracted
// from ZPINIT_MEMORY_BYTES. ScaleUpAfter / ScaleDownAfter set the
// per-direction debounce for the live resource watcher: a change has
// to hold for the configured duration before it is committed (and
// reload_on_change services are reloaded). Defaults: 5 s up, 30 s
// down — eager scale-up, patient scale-down.
type Resources struct {
	ReserveCPU     float64  `toml:"reserve_cpu"`
	ReserveMemory  ByteSize `toml:"reserve_memory"`
	ScaleUpAfter   Duration `toml:"scale_up_after"`
	ScaleDownAfter Duration `toml:"scale_down_after"`
	// PollInterval is how often the watcher re-detects on its own.
	// It is a BACKSTOP: inotify on the cgroup limit files catches
	// every runtime-driven quota change in milliseconds, and this
	// only covers what inotify cannot see. Default 15m; the one
	// reason to shorten it is a sandbox runtime whose cgroupfs
	// accepts an inotify watch but never delivers events, where the
	// backstop becomes the only trigger.
	PollInterval Duration `toml:"poll_interval"`
}

// Log destination keywords. Anything else in [log].stdout/stderr is
// an absolute file path.
const (
	LogInherit = "inherit"
	// LogStdout is valid for stderr only: stderr follows stdout to
	// wherever that goes (the same file, or the container's stdout).
	LogStdout = "stdout"
)

// Rotation defaults for file log destinations, matching supervisord's
// (50MB, 10 backups) so a migrated fleet keeps its disk footprint.
const (
	DefaultLogMaxSize = ByteSize(50 * 1024 * 1024)
	DefaultLogBackups = 10
	// MaxLogBackups bounds the rename chain one rotation walks.
	MaxLogBackups = 1000
)

// IsLogFile reports whether a [log] destination names a file, as
// opposed to a keyword ("inherit", "stdout") or the unset value.
func IsLogFile(spec string) bool {
	return spec != "" && spec != LogInherit && spec != LogStdout
}

// Logging is a service's [log] table. The rotation settings are
// pointers so "unset" (inherit the [log] defaults from zpinit.toml)
// differs from an explicit zero: max_size = 0 and max_age = 0 turn
// that trigger off, backups = 0 truncates without keeping a copy,
// compress = false overrides a global true. Load fills all four in.
type Logging struct {
	Stdout   string    `toml:"stdout"`
	Stderr   string    `toml:"stderr"`
	MaxSize  *ByteSize `toml:"max_size"`
	MaxAge   *Duration `toml:"max_age"`
	Backups  *int      `toml:"backups"`
	Compress *bool     `toml:"compress"`
}

// RotateAge is the time since the last rotation after which a file
// destination is rotated regardless of size; 0 means never.
func (l Logging) RotateAge() time.Duration {
	if l.MaxAge == nil {
		return 0
	}
	return l.MaxAge.Std()
}

// RotateCompress reports whether rotated copies are gzipped.
func (l Logging) RotateCompress() bool {
	return l.Compress != nil && *l.Compress
}

// RotateSize is the size above which a file destination is rotated;
// 0 means never.
func (l Logging) RotateSize() uint64 {
	if l.MaxSize == nil {
		return DefaultLogMaxSize.Bytes()
	}
	return l.MaxSize.Bytes()
}

// RotateBackups is how many rotated copies (path.1 .. path.N) are kept.
func (l Logging) RotateBackups() int {
	if l.Backups == nil {
		return DefaultLogBackups
	}
	return *l.Backups
}

// LogDefaults is the [log] section of zpinit.toml: where services
// that do not set their own [log] destinations write, and the
// rotation limits every file destination gets unless the service
// overrides them. With Dir empty an unset destination stays "inherit".
type LogDefaults struct {
	// Dir, when set, gives every service a default log file:
	// <dir>/<name>.log for stdout and <dir>/<name>.err.log for stderr.
	Dir string `toml:"dir"`
	// Stderr may be "stdout" to make stderr follow stdout by default.
	Stderr   string    `toml:"stderr"`
	MaxSize  *ByteSize `toml:"max_size"`
	MaxAge   *Duration `toml:"max_age"`
	Backups  *int      `toml:"backups"`
	Compress *bool     `toml:"compress"`
}

type Ready struct {
	Command   []string       `toml:"command"`
	Interval  Duration       `toml:"interval"`
	Timeout   Duration       `toml:"timeout"`
	OnTimeout ReadyOnTimeout `toml:"on_timeout"`
}

type Service struct {
	// Filename is the on-disk basename (e.g. "10_mysql.toml"). It determines
	// start order. Set by the loader, not from TOML.
	Filename string `toml:"-"`

	Name              string   `toml:"name"`
	Command           []string `toml:"command"`
	Cwd               string   `toml:"cwd"`
	User              string   `toml:"user"`
	Group             string   `toml:"group"`
	Restart           Restart  `toml:"restart"`
	BackoffInitial    Duration `toml:"backoff_initial"`
	BackoffMax        Duration `toml:"backoff_max"`
	BackoffResetAfter Duration `toml:"backoff_reset_after"`
	StopSignal        string   `toml:"stop_signal"`
	StopTimeout       Duration `toml:"stop_timeout"`
	// OnBootFailure governs whether this service failing its initial
	// boot aborts the container. Defaults to "fail". Only the initial
	// boot consults it: a reload-added service that fails to boot has
	// never been able to take the container down.
	OnBootFailure OnBootFailure `toml:"on_boot_failure"`
	// Reloadable defaults to true. Pointer so we can distinguish "unset"
	// from "explicitly false".
	Reloadable *bool             `toml:"reloadable"`
	Env        map[string]string `toml:"env"`
	Log        Logging           `toml:"log"`
	Ready      *Ready            `toml:"ready"`

	// Replicas declares the number of independent copies of Command
	// to supervise. Accepts an integer (`replicas = 3`) or the
	// string `"auto"` (`replicas = "auto"`). For static counts each
	// replica is a first-class Runner with its own PID, log file,
	// and crash budget; ZPINIT_REPLICA_INDEX is injected when N>1.
	// For auto, zpinit computes the count from the detected CPU
	// budget at boot and updates it on every watcher-driven resource
	// change, clamped to [ReplicasMin, ReplicasMax] when set.
	// Replicas of an app that binds a port without SO_REUSEPORT
	// will conflict on EADDRINUSE; see the README's "Node.js
	// clustering" section. `zpinit doctor` catches common cases
	// pre-boot.
	Replicas Replicas `toml:"replicas"`

	// ReplicasMin / ReplicasMax bound the auto-computed replica
	// count. Both optional. Default min = 1 (zpinit always runs at
	// least one replica). Default max = unbounded — the natural
	// CPU-derived count caps unless overridden. Setting min > the
	// natural count is the way to express "more than CPU count for
	// I/O-bound workloads" (a queue worker that should run 16 even
	// on a 2-CPU host).
	ReplicasMin int `toml:"replicas_min"`
	ReplicasMax int `toml:"replicas_max"`

	// ReloadSignal, if set, replaces the default stop+start cycle of
	// `zpctl reload <name>` with an in-place signal to the service's
	// process group. Use for apps that re-read their config on a
	// known signal (nginx HUP, php-fpm USR2). Mutually exclusive with
	// ReloadCommand.
	ReloadSignal string `toml:"reload_signal"`

	// ReloadCommand, if set, replaces the default stop+start cycle of
	// `zpctl reload <name>` with a one-shot command that talks to the
	// live process via its own IPC (e.g. `nginx -s reload`). The
	// command runs with the service's env, user, group and cwd;
	// stdout/stderr go to zpinit's own; non-zero exit is logged but
	// does not kill the service. Mutually exclusive with ReloadSignal.
	ReloadCommand []string `toml:"reload_command"`

	// ReloadOnChange lists the resource dimensions that, when their
	// exposed value moves (ZPINIT_CPU_COUNT for "cpu",
	// ZPINIT_MEMORY_BYTES for "memory"), cause zpinit to perform a
	// reload action on this service. The action is whatever
	// ReloadSignal/ReloadCommand declares, falling back to full
	// restart if neither is set. Empty or nil disables the trigger.
	ReloadOnChange []string `toml:"reload_on_change"`

	// Pdeathsig, when explicitly false, drops the parent-death SIGKILL
	// zpinit sets on the service's process. Default (nil) is true:
	// the service dies with its supervisor. Opting out lets a service
	// outlive a zpinit restart, which a host-side zpinit supervising
	// long-lived shims wants for in-place upgrades. Pointer so "unset"
	// and "explicitly true" both mean the default.
	Pdeathsig *bool `toml:"pdeathsig"`

	// MaxConsecutiveCrashes overrides the retry budget after which the
	// service goes FATAL. nil means DefaultMaxConsecutiveCrashes; 0
	// means never give up (Docker's `--restart always`).
	MaxConsecutiveCrashes *int `toml:"max_consecutive_crashes"`
}

// DefaultMaxConsecutiveCrashes is the retry budget a service gets when
// it does not set max_consecutive_crashes.
const DefaultMaxConsecutiveCrashes = 5

// CrashBudget returns the number of consecutive crashes after which
// the service goes FATAL, or 0 for "never".
func (s Service) CrashBudget() int {
	if s.MaxConsecutiveCrashes == nil {
		return DefaultMaxConsecutiveCrashes
	}
	return *s.MaxConsecutiveCrashes
}

// WantsPdeathsig reports whether the service's process gets the
// parent-death SIGKILL (the default).
func (s Service) WantsPdeathsig() bool {
	return s.Pdeathsig == nil || *s.Pdeathsig
}

// IsReloadable returns true unless the service explicitly set
// reloadable=false. Value receiver so callers holding a Service
// (rather than *Service) can call it directly.
func (s Service) IsReloadable() bool {
	return s.Reloadable == nil || *s.Reloadable
}

type Config struct {
	Dir      string
	Globals  Globals
	Services []Service // sorted by Filename
	Warnings []string  // non-fatal issues collected during load
	// SkippedFiles records service files that failed to parse or
	// validate and were left out of Services. Per-file isolation:
	// one malformed file does not abort the whole load, so the valid
	// files still appear in Services. Callers report these and decide
	// the exit code (zpctl/--check-config exit non-zero; daemon boot
	// logs and continues). Ordered by filename, matching the load walk.
	SkippedFiles []FileError
}

// NeedsResourceWatch reports whether any service depends on LIVE
// resource detection, i.e. on the watcher committing deltas after
// boot. Two features consume a Change and nothing else does:
//
//   - `replicas = "auto"`: the scaler rebalances the replica count on
//     every committed delta.
//   - `reload_on_change`: the listed dimensions trigger a per-service
//     reload action when they move.
//
// With neither present the watcher's commits have no consumer, so
// runSupervise does not start it and ZPINIT_CPU_COUNT /
// ZPINIT_CPU_QUOTA / ZPINIT_MEMORY_BYTES keep their boot-time detected
// values for the container's life. That is a deliberate trade: a
// poll loop per container costs every container on a shared node a
// wakeup per second to track a cgroup quota that changes about never,
// and a service that wants live values opts in with reload_on_change.
//
// Re-evaluated after every reload (see Orchestrator.SetConfigCommitHook):
// a reload can introduce the first such service into a container that
// booted without one.
func (c *Config) NeedsResourceWatch() bool {
	for _, s := range c.Services {
		if s.Replicas.Auto || len(s.ReloadOnChange) > 0 {
			return true
		}
	}
	return false
}

// FileError pairs a service file's basename with the parse or
// validation error that caused the loader to skip it. File is the
// on-disk basename (e.g. "0050_apache2.toml"), which is also the diff
// key, so the supervisor can match a skipped file against a running
// runner and leave it untouched rather than tearing it down.
type FileError struct {
	File string
	Err  error
}

func (fe FileError) Error() string { return fe.File + ": " + fe.Err.Error() }

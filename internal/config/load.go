package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/0ploy/zpinit/internal/entrypoint"
	"github.com/0ploy/zpinit/internal/resources"
)

const (
	globalsFile   = "zpinit.toml"
	servicesDir   = "services"
	entrypointDir = "entrypoint.d"
)

var (
	namePattern   = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	prefixStrip   = regexp.MustCompile(`^\d+[-_]?`)
	envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Load reads zpinit.toml and services/*.toml from dir, applies defaults,
// validates everything, and returns a fully-populated Config. On validation
// failure it returns an error that wraps every problem found, so several
// mistakes can be fixed in one cycle instead of one per run.
//
// If dir doesn't exist the returned error wraps fs.ErrNotExist, so callers
// that want to permit a missing default config dir (wrap-mode-with-no-config)
// can detect it via errors.Is and fall back to NewEmpty.
func Load(dir string) (*Config, error) {
	src, err := ReadSource(dir)
	if err != nil {
		return nil, err
	}
	return load(dir, src, true)
}

// Source is the text of a configuration: zpinit.toml and every service
// file the loader considers, as read at one moment. Splitting "read the
// files" from "parse them" lets a caller keep the exact text a Config
// was parsed from: an in-place upgrade hands it to the next zpinit,
// which parses it again with its own loader instead of trusting the
// disk to still say the same thing.
type Source struct {
	// HasGlobals is false when there is no zpinit.toml.
	HasGlobals bool   `json:"has_globals"`
	Globals    string `json:"globals,omitempty"`
	// Services maps a service file's basename to its text. Only names
	// the loader accepts (see serviceFileLoadable) are present.
	Services map[string]string `json:"services,omitempty"`
	// Unreadable maps a service file's basename to why it could not be
	// read. Such a file is skipped like one that fails to parse.
	Unreadable map[string]string `json:"unreadable,omitempty"`
}

// ReadSource reads the configuration text under dir without parsing it.
// Its errors are the directory-level ones Load reports: a missing or
// non-directory dir, an unreadable zpinit.toml or services directory.
func ReadSource(dir string) (*Source, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("config dir %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", dir)
	}

	src := &Source{}
	gpath := filepath.Join(dir, globalsFile)
	switch b, err := os.ReadFile(gpath); {
	case err == nil:
		src.HasGlobals, src.Globals = true, string(b)
	case errors.Is(err, fs.ErrNotExist):
	default:
		return nil, fmt.Errorf("read %s: %w", gpath, err)
	}

	sdir := filepath.Join(dir, servicesDir)
	entries, err := os.ReadDir(sdir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return src, nil
		}
		return nil, fmt.Errorf("read %s: %w", sdir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !serviceFileLoadable(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(sdir, e.Name()))
		if err != nil {
			if src.Unreadable == nil {
				src.Unreadable = map[string]string{}
			}
			src.Unreadable[e.Name()] = err.Error()
			continue
		}
		if src.Services == nil {
			src.Services = map[string]string{}
		}
		src.Services[e.Name()] = string(b)
	}
	return src, nil
}

// LoadSource parses and validates a configuration from its text, the
// way Load does from disk. dir is recorded as the Config's Dir (where a
// later reload reads from); nothing is read from it. The entrypoint.d
// check Load makes for --check-config is left out: it looks at the
// disk, and a Config built from a Source depends on the Source alone.
func LoadSource(dir string, src *Source) (*Config, error) {
	return load(dir, src, false)
}

func load(dir string, src *Source, scanEntrypointDir bool) (*Config, error) {
	cfg := &Config{Dir: dir}

	unknown, err := loadGlobals(filepath.Join(dir, globalsFile), src, &cfg.Globals)
	if err != nil {
		return nil, err
	}
	if len(unknown) > 0 {
		cfg.Warnings = append(cfg.Warnings,
			fmt.Sprintf("%s: unknown keys ignored: %s", globalsFile, strings.Join(unknown, ", ")))
	}
	applyGlobalDefaults(&cfg.Globals)

	loadServices(src, cfg)

	if scanEntrypointDir {
		if err := scanEntrypoint(filepath.Join(dir, entrypointDir), cfg); err != nil {
			return nil, err
		}
	}

	if err := validate(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// NewEmpty returns a Config with global defaults applied and no
// services or entrypoint scripts. Used when the config dir is missing
// at the default path: zpinit can still wrap a CMD with sensible
// defaults rather than refusing to start, mirroring tini's behavior of
// "give me a CMD and I'll just exec it." Operators who pass --config
// explicitly still get a hard error if the path is missing, since that
// is unambiguously a typo or mount mistake.
func NewEmpty(dir string) *Config {
	cfg := &Config{Dir: dir}
	applyGlobalDefaults(&cfg.Globals)
	return cfg
}

// loadGlobals decodes zpinit.toml and returns the keys it does not
// know. Those are reported, not fatal: this file decides whether PID 1
// comes up at all, and a typo or a key written for a newer zpinit must
// not cost the whole container. Service files stay strict (a skipped
// file takes down one service, and a misspelled `user` must not turn
// into a service silently running as root).
func loadGlobals(path string, src *Source, g *Globals) ([]string, error) {
	if !src.HasGlobals {
		return nil, nil
	}
	md, err := toml.Decode(src.Globals, g)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var unknown []string
	for _, k := range md.Undecoded() {
		unknown = append(unknown, k.String())
	}
	return unknown, nil
}

func applyGlobalDefaults(g *Globals) {
	if g.EntrypointOnFailure == "" {
		g.EntrypointOnFailure = EntrypointFail
	}
	if g.EntrypointScriptTimeout == 0 {
		g.EntrypointScriptTimeout = Duration(5 * time.Minute)
	}
	if g.BootTimeout == 0 {
		g.BootTimeout = Duration(60 * time.Second)
	}
	if g.DefaultStopSignal == "" {
		g.DefaultStopSignal = "TERM"
	}
	if g.DefaultStopTimeout == 0 {
		g.DefaultStopTimeout = Duration(10 * time.Second)
	}
	if g.ExitCodeFrom == "" {
		g.ExitCodeFrom = "default"
	}
	if g.ControlSocket == "" {
		g.ControlSocket = "/run/zpinit.sock"
	}
	if g.Resources.ScaleUpAfter == 0 {
		g.Resources.ScaleUpAfter = Duration(5 * time.Second)
	}
	if g.Resources.ScaleDownAfter == 0 {
		g.Resources.ScaleDownAfter = Duration(30 * time.Second)
	}
	if g.Resources.PollInterval == 0 {
		// Backstop only; inotify is the primary trigger. Long on
		// purpose: a host running hundreds of containers pays this
		// wakeup once per container per interval.
		g.Resources.PollInterval = Duration(15 * time.Minute)
	}
	if g.Log.MaxSize == nil {
		v := DefaultLogMaxSize
		g.Log.MaxSize = &v
	}
	if g.Log.Backups == nil {
		v := DefaultLogBackups
		g.Log.Backups = &v
	}
}

// serviceFileLoadable reports whether a name under services/ is a
// service file the loader reads.
//
// Dotfiles and the `.disabled` suffix convention are skipped so the
// loader matches entrypoint.d's hidden/disabled rules. An operator can
// park a service file out of rotation with
//
//	mv 20_worker.toml 20_worker.toml.disabled
//
// without renaming away from .toml and without `zpctl reread`
// complaining. Editor swap files (`.foo.toml.swp`, `#foo.toml`-style
// autosave variants) also become safe to leave in services/ during
// edits because the `.foo.toml` branch is hidden and `.swp` is not
// `.toml`.
func serviceFileLoadable(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".disabled") {
		return false
	}
	return strings.HasSuffix(name, ".toml")
}

func loadServices(src *Source, cfg *Config) {
	names := make([]string, 0, len(src.Services)+len(src.Unreadable))
	for name := range src.Services {
		names = append(names, name)
	}
	for name := range src.Unreadable {
		names = append(names, name)
	}
	// Sorted by name: the boot order is load-bearing and must depend on
	// neither the OS nor map iteration.
	sort.Strings(names)

	for _, name := range names {
		// Per-file isolation: a file that fails to read, parse or
		// validate is recorded and skipped, never aborting the batch. A
		// single malformed file (e.g. a stray `replicas = ""` from a
		// config generator) must not stop unrelated, valid services from
		// loading. Cross-service checks (name collisions,
		// exit_code_from) stay in validate() and remain fatal: those
		// aren't "one bad file" but genuine whole-config conflicts.
		if why, bad := src.Unreadable[name]; bad {
			cfg.SkippedFiles = append(cfg.SkippedFiles, FileError{File: name, Err: errors.New(why)})
			continue
		}
		svc, ferr := loadServiceFile(src.Services[name], name, &cfg.Globals)
		if ferr != nil {
			cfg.SkippedFiles = append(cfg.SkippedFiles, FileError{File: name, Err: ferr})
			continue
		}
		cfg.Services = append(cfg.Services, *svc)
	}
}

// loadServiceFile decodes, defaults, and per-service-validates a single
// service file from its text. The returned error is everything wrong
// with this file, joined into one message so an operator can fix all of
// it in one pass (matching validate()'s aggregate-then-report behavior,
// scoped to the file). It never touches other files, so the caller can
// isolate the failure.
func loadServiceFile(text, name string, g *Globals) (*Service, error) {
	var svc Service
	md, err := toml.Decode(text, &svc)
	if err != nil {
		return nil, err
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("unknown keys: %s", joinKeys(undecoded))
	}
	svc.Filename = name
	if svc.Name == "" {
		svc.Name = nameFromFilename(name)
	}
	applyServiceDefaults(&svc, g, md.IsDefined("reload_on_change"))
	if errs := validateService(&svc); len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "; "))
	}
	return &svc, nil
}

// ServiceFileInfo describes one service file found on disk, with its
// resolved service name and whether the loader currently enables it.
// Used by `zpctl resolve` so a machine consumer can locate the source
// TOML without reimplementing zpinit's name resolution.
type ServiceFileInfo struct {
	Name    string // resolved service name (name= override, else prefix-stripped filename)
	Path    string // absolute path to the file on disk
	Enabled bool   // false for the `.disabled` convention; true otherwise
}

// ScanServiceFiles lists every service file under root/services,
// including the `.disabled` ones the loader skips, with the service
// name each resolves to. Unlike Load it does not validate or apply
// defaults: it answers "what file does this name come from, and is it
// active?" for `zpctl resolve`. Dotfiles (editor swap/autosave) and
// non-.toml files are skipped, matching loadServices. A missing
// services dir is not an error (returns an empty slice).
func ScanServiceFiles(root string) ([]ServiceFileInfo, error) {
	dir := filepath.Join(root, servicesDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	var out []ServiceFileInfo
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		// A `.disabled` file resolves by stripping the suffix and
		// deriving from the underlying .toml name, so `resolve` can
		// still locate a parked service.
		enabled := true
		tomlName := name
		if strings.HasSuffix(name, ".disabled") {
			enabled = false
			tomlName = strings.TrimSuffix(name, ".disabled")
		}
		if !strings.HasSuffix(tomlName, ".toml") {
			continue
		}
		path := filepath.Join(dir, name)
		abs, err := filepath.Abs(path)
		if err != nil {
			abs = path
		}
		out = append(out, ServiceFileInfo{
			Name:    serviceNameForFile(path, tomlName),
			Path:    abs,
			Enabled: enabled,
		})
	}
	return out, nil
}

// serviceNameForFile resolves a service file's name the same way
// loadServices does: an explicit name= in the TOML wins, otherwise the
// prefix-stripped filename. Decode is best-effort: a file mid-edit that
// fails to parse falls back to the filename-derived name so `resolve`
// still returns something useful.
func serviceNameForFile(path, tomlFilename string) string {
	var svc Service
	if _, err := toml.DecodeFile(path, &svc); err == nil && svc.Name != "" {
		return svc.Name
	}
	return nameFromFilename(tomlFilename)
}

// nameFromFilename strips a leading numeric prefix (with optional - or _
// separator) and the .toml suffix.
//
//	10_mysql.toml -> "mysql"
//	30-nginx.toml -> "nginx"
//	cron.toml     -> "cron"
//	99_worker.toml -> "worker"
func nameFromFilename(filename string) string {
	base := strings.TrimSuffix(filename, ".toml")
	return prefixStrip.ReplaceAllString(base, "")
}

// MaxReplicas caps Replicas. The cap prevents accidental fork-bombs
// from typos (replicas = 1000); 64 is generous for any real workload
// zpinit targets. Promote to a config knob only if anyone asks.
const MaxReplicas = 64

// reservedReplicaIndexKey is owned by the supervisor: it gets injected
// into each replica's env in `expandServiceToRunners` and must not be
// overridden by globals or per-service `[env]`. Validation rejects it
// in either place so operators don't silently shadow the supervisor's
// per-replica value via the env-merge precedence chain.
const reservedReplicaIndexKey = "ZPINIT_REPLICA_INDEX"

// reservedEnvKeys collects every env key zpinit injects into a
// child's environment. Operator [env] tables (globals or per-service)
// may not set these: the supervisor's value would lose the merge race
// in some code paths and win in others, depending on layer order, so
// allowing user overrides makes behavior position-dependent and
// confusing. Validation rejects them outright.
var reservedEnvKeys = []string{
	reservedReplicaIndexKey,
	resources.EnvCPUCount,
	resources.EnvCPUQuota,
	resources.EnvMemoryBytes,
}

func isReservedEnvKey(k string) bool {
	for _, r := range reservedEnvKeys {
		if k == r {
			return true
		}
	}
	return false
}

func applyServiceDefaults(s *Service, g *Globals, reloadOnChangeSet bool) {
	if !s.Replicas.Auto && s.Replicas.N == 0 {
		// "replicas key absent" maps to a single static copy.
		// Auto-mode services leave N == 0 here; the orchestrator's
		// scaler resolves the initial target from the boot-time
		// resource snapshot.
		s.Replicas.N = 1
	}
	// `replicas = "auto"` implies the operator wants the workers to
	// track resource changes. Default reload_on_change to both
	// dimensions if the key was not set; explicit `[]` opts out.
	// MetaData.IsDefined distinguishes the two cases at decode time.
	if s.Replicas.Auto && !reloadOnChangeSet {
		s.ReloadOnChange = []string{"cpu", "memory"}
	}
	if s.Restart == "" {
		s.Restart = RestartAlways
	}
	if s.OnBootFailure == "" {
		s.OnBootFailure = BootFail
	}
	if s.BackoffInitial == 0 {
		s.BackoffInitial = Duration(1 * time.Second)
	}
	if s.BackoffMax == 0 {
		s.BackoffMax = Duration(30 * time.Second)
	}
	if s.BackoffResetAfter == 0 {
		s.BackoffResetAfter = Duration(60 * time.Second)
	}
	if s.StopSignal == "" {
		s.StopSignal = g.DefaultStopSignal
	}
	if s.StopTimeout == 0 {
		s.StopTimeout = g.DefaultStopTimeout
	}
	// An unset destination takes the [log] default from zpinit.toml:
	// a file under dir when one is configured, else the container's
	// own stream. An explicit "inherit" always wins over dir.
	if s.Log.Stdout == "" {
		if g.Log.Dir != "" {
			s.Log.Stdout = filepath.Join(g.Log.Dir, s.Name+".log")
		} else {
			s.Log.Stdout = LogInherit
		}
	}
	if s.Log.Stderr == "" {
		switch {
		case g.Log.Stderr == LogStdout:
			s.Log.Stderr = LogStdout
		case g.Log.Dir != "":
			s.Log.Stderr = filepath.Join(g.Log.Dir, s.Name+".err.log")
		default:
			s.Log.Stderr = LogInherit
		}
	}
	// Copies, so no two services (or a service and the globals) alias
	// one pointer.
	if s.Log.MaxSize == nil && g.Log.MaxSize != nil {
		v := *g.Log.MaxSize
		s.Log.MaxSize = &v
	}
	if s.Log.Backups == nil && g.Log.Backups != nil {
		v := *g.Log.Backups
		s.Log.Backups = &v
	}
	if s.Log.MaxAge == nil && g.Log.MaxAge != nil {
		v := *g.Log.MaxAge
		s.Log.MaxAge = &v
	}
	if s.Log.Compress == nil && g.Log.Compress != nil {
		v := *g.Log.Compress
		s.Log.Compress = &v
	}
	if s.Ready != nil {
		if s.Ready.Interval == 0 {
			s.Ready.Interval = Duration(500 * time.Millisecond)
		}
		if s.Ready.Timeout == 0 {
			s.Ready.Timeout = Duration(30 * time.Second)
		}
		if s.Ready.OnTimeout == "" {
			s.Ready.OnTimeout = ReadyFail
		}
	}
}

// scanEntrypoint inspects entrypoint.d/ and warns about non-executable
// files; the file list itself is regenerated at run time, but we want to
// surface likely mistakes during --check-config. Filtering (hidden /
// .disabled) is delegated to entrypoint.ScanDir so --check-config, --plan,
// and the runtime agree on which files count.
func scanEntrypoint(dir string, cfg *Config) error {
	entries, err := entrypoint.ScanDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Executable {
			cfg.Warnings = append(cfg.Warnings,
				fmt.Sprintf("entrypoint.d/%s is not executable; will be skipped at runtime", e.Name))
		}
	}
	return nil
}

func validate(cfg *Config) error {
	var errs []string

	switch cfg.Globals.EntrypointOnFailure {
	case EntrypointFail, EntrypointContinue:
	default:
		errs = append(errs, fmt.Sprintf("entrypoint_on_failure must be 'fail' or 'continue', got %q", cfg.Globals.EntrypointOnFailure))
	}
	if _, ok := ParseSignal(cfg.Globals.DefaultStopSignal); !ok {
		errs = append(errs, fmt.Sprintf("default_stop_signal %q is not a recognised signal name", cfg.Globals.DefaultStopSignal))
	}
	if !filepath.IsAbs(cfg.Globals.ControlSocket) {
		errs = append(errs, fmt.Sprintf("control_socket %q must be an absolute path", cfg.Globals.ControlSocket))
	}
	for k := range cfg.Globals.Env {
		if !envKeyPattern.MatchString(k) {
			errs = append(errs, fmt.Sprintf("env key %q must match %s", k, envKeyPattern))
		}
		if isReservedEnvKey(k) {
			errs = append(errs, fmt.Sprintf("env key %q is reserved (managed by the supervisor)", k))
		}
	}
	if cfg.Globals.Resources.ReserveCPU < 0 {
		errs = append(errs, fmt.Sprintf("[resources].reserve_cpu must be >= 0, got %v", cfg.Globals.Resources.ReserveCPU))
	}
	if cfg.Globals.Resources.ScaleUpAfter < 0 {
		errs = append(errs, "[resources].scale_up_after must be >= 0")
	}
	if cfg.Globals.Resources.ScaleDownAfter < 0 {
		errs = append(errs, "[resources].scale_down_after must be >= 0")
	}
	if cfg.Globals.Resources.PollInterval < 0 {
		errs = append(errs, "[resources].poll_interval must be >= 0")
	}
	// Negative durations parse fine ("-5s") but are born-expired
	// contexts or instant SIGKILL escalations at runtime; a config
	// that passes --check-config must not fail every boot.
	if d := cfg.Globals.Log.Dir; d != "" && !filepath.IsAbs(d) {
		errs = append(errs, fmt.Sprintf("[log].dir %q must be an absolute path", d))
	}
	if v := cfg.Globals.Log.Stderr; v != "" && v != LogStdout {
		errs = append(errs, fmt.Sprintf("[log].stderr in zpinit.toml must be %q or unset, got %q", LogStdout, v))
	}
	if b := cfg.Globals.Log.Backups; b != nil && (*b < 0 || *b > MaxLogBackups) {
		errs = append(errs, fmt.Sprintf("[log].backups must be between 0 and %d, got %d", MaxLogBackups, *b))
	}
	if a := cfg.Globals.Log.MaxAge; a != nil && *a < 0 {
		errs = append(errs, "[log].max_age must be >= 0")
	}
	if cfg.Globals.BootTimeout < 0 {
		errs = append(errs, "boot_timeout must be >= 0")
	}
	if cfg.Globals.EntrypointScriptTimeout < 0 {
		errs = append(errs, "entrypoint_script_timeout must be >= 0")
	}

	// Cross-service checks operate only on services that survived
	// per-file validation (validateService ran during load). A name
	// collision is a genuine whole-config conflict, not a single bad
	// file, so it stays fatal here.
	nameToFile := map[string]string{}
	for i := range cfg.Services {
		s := &cfg.Services[i]
		if other, ok := nameToFile[s.Name]; ok {
			errs = append(errs, fmt.Sprintf("name collision: %s and %s both resolve to %q", other, s.Filename, s.Name))
		} else {
			nameToFile[s.Name] = s.Filename
		}
	}

	if cfg.Globals.ExitCodeFrom != "default" {
		if _, ok := nameToFile[cfg.Globals.ExitCodeFrom]; !ok {
			// Deliberately fatal even though per-file failures normally
			// only skip the file: exit_code_from names the service whose
			// exit decides the container's fate, and booting without it
			// would supervise a workload that can never exit correctly.
			// If the target's own file is among the skipped ones, point
			// the operator there instead of at a phantom typo.
			msg := fmt.Sprintf("exit_code_from = %q references unknown service", cfg.Globals.ExitCodeFrom)
			if len(cfg.SkippedFiles) > 0 {
				files := make([]string, 0, len(cfg.SkippedFiles))
				for _, fe := range cfg.SkippedFiles {
					files = append(files, fe.File)
				}
				msg += fmt.Sprintf(" (service files were skipped due to errors: %s; if the target lives in one of them, fix that file)", strings.Join(files, ", "))
			}
			errs = append(errs, msg)
		} else {
			for _, s := range cfg.Services {
				if s.Name != cfg.Globals.ExitCodeFrom {
					continue
				}
				if s.Replicas.Auto {
					errs = append(errs, fmt.Sprintf("exit_code_from = %q references a service with replicas = \"auto\"; the combination is ambiguous", cfg.Globals.ExitCodeFrom))
					break
				}
				if s.Replicas.N > 1 {
					errs = append(errs, fmt.Sprintf("exit_code_from = %q references a replicated service (replicas=%d); the combination is ambiguous", cfg.Globals.ExitCodeFrom, s.Replicas.N))
					break
				}
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("config validation failed:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// validateService checks a single, already-defaulted service in
// isolation and returns every problem it finds (so the caller can
// report them all at once). It deliberately excludes cross-service
// concerns (name collisions, exit_code_from) which validate() handles
// against the full surviving set. Run per-file during load so an
// invalid service file is skipped rather than aborting the batch.
func validateService(s *Service) []string {
	var errs []string
	if !namePattern.MatchString(s.Name) {
		errs = append(errs, fmt.Sprintf("name %q must match %s", s.Name, namePattern))
	}
	if len(s.Command) == 0 {
		errs = append(errs, "command is required")
	}
	switch s.Restart {
	case RestartAlways, RestartOnFailure, RestartNever:
	default:
		errs = append(errs, fmt.Sprintf("restart must be 'always', 'on-failure', or 'never'; got %q", s.Restart))
	}
	switch s.OnBootFailure {
	case BootFail, BootContinue:
	default:
		errs = append(errs, fmt.Sprintf("on_boot_failure must be 'fail' or 'continue'; got %q", s.OnBootFailure))
	}
	if _, ok := ParseSignal(s.StopSignal); !ok {
		errs = append(errs, fmt.Sprintf("stop_signal %q is not a recognised signal name", s.StopSignal))
	}
	if s.Replicas.Auto {
		if s.Restart == RestartNever {
			errs = append(errs, "replicas = \"auto\" is incompatible with restart = \"never\"")
		}
		if s.ReplicasMin < 0 {
			errs = append(errs, fmt.Sprintf("replicas_min must be >= 0, got %d", s.ReplicasMin))
		}
		if s.ReplicasMax < 0 {
			errs = append(errs, fmt.Sprintf("replicas_max must be >= 0, got %d", s.ReplicasMax))
		}
		if s.ReplicasMin > 0 && s.ReplicasMax > 0 && s.ReplicasMin > s.ReplicasMax {
			errs = append(errs, fmt.Sprintf("replicas_min (%d) must be <= replicas_max (%d)", s.ReplicasMin, s.ReplicasMax))
		}
		if s.ReplicasMax > MaxReplicas {
			errs = append(errs, fmt.Sprintf("replicas_max must be <= %d, got %d", MaxReplicas, s.ReplicasMax))
		}
		if s.ReplicasMin > MaxReplicas {
			errs = append(errs, fmt.Sprintf("replicas_min must be <= %d, got %d", MaxReplicas, s.ReplicasMin))
		}
	} else {
		if s.Replicas.N < 1 {
			errs = append(errs, "replicas must be >= 1")
		}
		if s.Replicas.N > MaxReplicas {
			errs = append(errs, fmt.Sprintf("replicas must be <= %d (got %d)", MaxReplicas, s.Replicas.N))
		}
		if s.ReplicasMin != 0 || s.ReplicasMax != 0 {
			errs = append(errs, "replicas_min / replicas_max only apply when replicas = \"auto\"")
		}
	}
	if s.MaxConsecutiveCrashes != nil && *s.MaxConsecutiveCrashes < 0 {
		errs = append(errs, fmt.Sprintf("max_consecutive_crashes must be >= 0 (0 = never give up), got %d", *s.MaxConsecutiveCrashes))
	}
	if s.ReloadSignal != "" && len(s.ReloadCommand) > 0 {
		errs = append(errs, "reload_signal and reload_command are mutually exclusive")
	}
	if s.ReloadSignal != "" {
		if _, ok := ParseSignal(s.ReloadSignal); !ok {
			errs = append(errs, fmt.Sprintf("reload_signal %q is not a recognised signal name", s.ReloadSignal))
		}
	}
	for _, dim := range s.ReloadOnChange {
		if dim != resources.DimCPU && dim != resources.DimMemory {
			errs = append(errs, fmt.Sprintf("reload_on_change entry %q must be %q or %q", dim, resources.DimCPU, resources.DimMemory))
		}
	}
	for k := range s.Env {
		if !envKeyPattern.MatchString(k) {
			errs = append(errs, fmt.Sprintf("env key %q must match %s", k, envKeyPattern))
		}
		if isReservedEnvKey(k) {
			errs = append(errs, fmt.Sprintf("env key %q is reserved (managed by the supervisor)", k))
		}
	}
	if s.Log.Stdout == LogStdout {
		errs = append(errs, "[log].stdout must be 'inherit' or an absolute path; 'stdout' is only valid for [log].stderr")
	} else if IsLogFile(s.Log.Stdout) && !filepath.IsAbs(s.Log.Stdout) {
		errs = append(errs, fmt.Sprintf("[log].stdout %q must be 'inherit' or an absolute path", s.Log.Stdout))
	}
	if IsLogFile(s.Log.Stderr) && !filepath.IsAbs(s.Log.Stderr) {
		errs = append(errs, fmt.Sprintf("[log].stderr %q must be 'inherit', 'stdout', or an absolute path", s.Log.Stderr))
	}
	if b := s.Log.Backups; b != nil && (*b < 0 || *b > MaxLogBackups) {
		errs = append(errs, fmt.Sprintf("[log].backups must be between 0 and %d, got %d", MaxLogBackups, *b))
	}
	if a := s.Log.MaxAge; a != nil && *a < 0 {
		errs = append(errs, "[log].max_age must be >= 0")
	}
	if s.Ready != nil {
		if len(s.Ready.Command) == 0 {
			errs = append(errs, "[ready].command is required when [ready] is set")
		}
		switch s.Ready.OnTimeout {
		case ReadyFail, ReadyContinue:
		default:
			errs = append(errs, fmt.Sprintf("[ready].on_timeout must be 'fail' or 'continue'; got %q", s.Ready.OnTimeout))
		}
		if s.Ready.Interval < 0 {
			errs = append(errs, "[ready].interval must be >= 0")
		}
		if s.Ready.Timeout < 0 {
			errs = append(errs, "[ready].timeout must be >= 0")
		}
	}
	// Negative durations parse fine ("-5s") but mean instant SIGKILL
	// escalation or busy-looping backoff at runtime; reject them at
	// --check-config time instead.
	for _, d := range []struct {
		name string
		v    Duration
	}{
		{"stop_timeout", s.StopTimeout},
		{"backoff_initial", s.BackoffInitial},
		{"backoff_max", s.BackoffMax},
		{"backoff_reset_after", s.BackoffResetAfter},
	} {
		if d.v < 0 {
			errs = append(errs, fmt.Sprintf("%s must be >= 0", d.name))
		}
	}
	return errs
}

func joinKeys(keys []toml.Key) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k.String()
	}
	return strings.Join(parts, ", ")
}

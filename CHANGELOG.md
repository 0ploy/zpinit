# Changelog

## Unreleased

### Added

- **`zpctl` without a command opens a prompt**, as `supervisorctl`
  does: it shows the status and then runs one command per line. Tab
  completes commands, options and service names, the arrow keys bring
  back earlier commands. Ctrl-C ends the running command (`tail -f`, a
  `stop` that waits) or drops the line being typed; `exit`, `quit` or
  Ctrl-D leave. This only happens on a terminal: in a script, a pipe or
  `docker exec` without `-t`, a bare `zpctl` still prints the help and
  exits 1. With a terminal that nobody types into (`docker exec -t`
  without `-i`) a bare `zpctl` now waits at the prompt, where it used
  to exit. The prompt needs nothing new from zpinit, so it works
  against an older one.

### Fixed

- **`zpctl COMMAND --help` prints the help for that command.** Before,
  `zpctl stop --help` sent `--help` to zpinit as a service name and
  answered `unknown service: --help`. `-h` works the same way.

## v0.13.0

### Changed

- **`zpctl stop` now returns once the service has stopped.** Before, it
  returned as soon as the stop was queued, while the process was still
  shutting down. A script that went on to work on the service's files
  (a database restore replacing the data directory) then ran next to a
  live process, and scripts written for `supervisorctl stop`, which has
  always waited, behaved differently under zpinit. The wait ends at the
  latest when `stop_timeout` runs out and the process is killed; a
  process that survives even that makes `zpctl stop` exit 1.
  `stop all` signals every service first and returns when the slowest
  one is down. `zpctl stop --no-wait` keeps the old behavior. `zpctl`
  and zpinit both have to be this version: with an older zpinit as
  PID 1, stop still returns at once.
- **`zpctl start`, `stop` and `restart` answer `NAME: started`,
  `NAME: stopped` and `NAME: restarted`.** Before, the lines read
  `NAME: start`, `NAME: stop` and `NAME: restart`, so a script that
  looked for supervisorctl's `NAME: stopped` or `NAME: started` took a
  successful call for a failed one. `stop --no-wait` answers
  `NAME: stopping` for a service that is still shutting down. Exit
  codes are unchanged.

## v0.12.0

### Added

- **`zpctl` has Tab completion for bash.** `zpctl completion bash`
  prints the script. It completes commands, their options, and the
  names of the running services (including `NAME/N` replicas and
  `all`), which it asks from zpinit when you press Tab; without a
  running zpinit it completes commands and options only. It needs bash
  4 or newer and no bash-completion package. Load it in an image with
  `zpctl completion bash > /etc/zpctl-completion.bash` and a line in
  `/etc/bash.bashrc` that sources the file (see the README); the
  `ghcr.io/0ploy/zpinit` playground image has it set up.

## v0.11.0

### Added

- **`zpctl upgrade` switches a running zpinit to a new binary without
  restarting anything.** Put the new binary where the old one was and
  run it: zpinit stays PID 1, every service keeps running with the
  same PID, and the new version supervises them from there. It exits
  0 when upgraded or already current and 1, with the reason, when it
  refuses. The new binary is checked before the switch, and one that
  cannot take over hands PID 1 back to the old one. zpinit does not
  download the binary, and the image still needs the new version.
  Unapplied config edits block an upgrade (run `zpctl update` first);
  not available in machine mode. See `docs/architecture.md`,
  "In-place upgrade".
- **`zpctl` colours its output on a terminal.** `zpctl status` shows
  the state column in colour (green `RUNNING`, red `BACKOFF` and
  `FATAL`, yellow `STOPPED` and `EXITED`, cyan while starting or
  stopping). `zpctl cat` highlights the `# PATH` header of each file
  and dims comments, `reread` and `update` colour their `+` / `-` /
  `~` markers and skipped files, and error messages are red. Piped or redirected
  output is unchanged, so scripts and parsers are not affected, and
  `status --json`, `resolve`, `pid` and `tail` are never coloured.
  `zpctl --color auto|always|never` overrides the detection;
  `NO_COLOR` and `TERM=dumb` turn it off. Note that `docker exec -t`
  counts as a terminal.

- **`zpinit --plan` prints how long a shutdown can take.** A
  `shutdown: up to ...` line gives the upper bound for the configured
  services, which are stopped one after another. The runtime's stop
  grace period (`docker stop -t`, `terminationGracePeriodSeconds`) has
  to cover the time the services need in sum, or it kills zpinit
  mid-shutdown; `docs/configuration.md` now explains how to size it.

### Changed

- **`reload_command` and `[ready]` probes run as the service's
  user.** Both now run with the service's `user`, `group` and `cwd`;
  before, they ran as zpinit (root) from zpinit's working directory
  whatever the service declared. A relative path in either command now
  resolves against `cwd`, and files they create belong to the service
  instead of root. If a service sets `user` and its reload command or
  probe needs root (a root-owned pid file or socket), that command
  stops working: check before upgrading. Services without `user` are
  unaffected.

- **`zpctl help` is grouped, shorter, and goes to stdout.** Commands
  are sorted into sections (services, inspect, configuration,
  supervisor), one line each in one aligned column, followed by the
  options, targets and exit codes. `zpctl help`, `-h` and `--help` now
  print to stdout, so `zpctl help | less` works; `zpctl` without a
  command still prints the help to stderr and exits 1. A mistyped
  option prints a one-line error and a pointer to `zpctl help` instead
  of the whole text.
- **As PID 1, zpinit no longer sets the parent-death signal on its
  services.** The kernel already ends every process in a container
  when PID 1 dies, and the signal would kill services during `zpctl
  upgrade`. `pdeathsig` in a service file now only has an effect when
  zpinit is not PID 1, where the default is unchanged.
- **An unknown key in `zpinit.toml` no longer stops zpinit from
  starting.** The key is named in a warning and ignored; every other
  setting in the file applies. Before, one typo or a key written for a
  newer version kept PID 1, and with it the container, from coming up.
  Syntax errors and invalid values are still fatal, and service files
  keep rejecting unknown keys (only that service is skipped).

### Fixed

- **`/run/zpinit/env` from the previous start was applied to the next
  one.** A container restarted in place (`docker restart`, a restart
  policy) keeps its filesystem, so variables an entrypoint script had
  written stayed set even when the script no longer wrote them, and a
  line like `PATH=/opt/bin:$PATH` grew by one entry per restart.
  zpinit now removes the file before the first script on every start.
  A file baked into the image is removed as well: put static defaults
  in `[env]`.

- **An `/run/zpinit/env` line over 64 KiB stopped the container from
  starting.** A long value written by an entrypoint script (a
  certificate bundle, a JSON blob) failed the boot with `token too
  long`. Lines up to 1 MiB are read now, and a longer one is reported
  with its line number.

- **A log directory or log file could be created readable by root
  only.** On a small share of boots, a directory zpinit created for a
  `[log]` path came out `0700`, or the log file `0600`, so non-root
  services and log shippers were locked out; on a volume that survived
  container restarts. The control socket is now set up before any
  service starts, which removes the cause. Directories and files that
  already have the wrong mode are not corrected: see
  `docs/troubleshooting.md`.

- **A stop during startup no longer counts as a failed boot.** A
  `docker stop` or pod deletion that arrived while a service was still
  starting or its `[ready]` probe was still polling made zpinit log
  `boot failed` and exit 1, so every rollout that replaced a container
  mid-start looked like a crash. zpinit now shuts down as it does after
  boot: same teardown, same exit code (0, or the `exit_code_from`
  service's), and services that had not started yet are not started.
  With `on_timeout = "continue"` the interrupted probe is no longer
  logged as passed.

- **Starting `zpinit` a second time no longer takes over a running
  supervisor.** Running `zpinit` without a command inside a container
  where it is already PID 1 reran `entrypoint.d`, started every service
  a second time, and replaced the control socket, so `zpctl` could not
  reach the real supervisor again until the container was restarted.
  A supervising zpinit now holds a lock on `<control_socket>.lock`, and
  a second start exits with status 1 and a message instead. The lock
  only protects against instances of this version or newer.

- **`zpctl restart`, `update` and `reload` no longer give up after 30
  seconds.** When a service needed close to 30s or more to stop, or an
  `update` restarted several services in a row, `zpctl` printed `read
  response: i/o timeout` and exited 2 ("daemon unreachable") while
  zpinit went on to finish the operation. These verbs now wait for the
  daemon's answer, which is bounded by the services' `stop_timeout`.

- **`zpctl tail` could print a block of NUL bytes.** When the log was
  rotated (truncated) at the moment `tail` read it, the output ended
  in up to 8 KiB of NULs. `tail` now returns only what it read.

- **`zpctl tail --follow` on a missing or unreadable log file exited
  0.** The error was printed as if it were log output. It now fails
  with exit 1, like `tail` without `--follow`.

- **`reserve_memory` at or above the container's memory limit made
  services see unlimited memory.** The subtraction ended at
  `ZPINIT_MEMORY_BYTES=0`, which means "unlimited", so a small
  container under a fleet-wide reserve sized its services for the host
  and got OOM-killed. Such a reserve is now not applied: services see
  the real limit, and boot and `zpinit --plan` print a warning.

- **A service with `replicas = "auto"` or `reload_on_change` added by
  a reload could run on stale CPU and memory values.** In a container
  that booted without such a service, limits changed afterwards
  (`docker update`, in-place resize) were not picked up when the first
  one was added: it got the boot-time replica count and `ZPINIT_*`
  values until the limits changed again. They are now corrected within
  the usual debounce window.

- **Several quick limit changes could leave services on the
  second-to-last value.** A change that arrived while zpinit was still
  scaling down for the previous one was lost. zpinit now always ends
  up on the latest limits.

- **`reloadable = false` was ignored on resource changes.** A service
  with `reload_on_change`, or with `replicas = "auto"` (which implies
  it), was restarted on every CPU or memory limit change even with
  `reloadable = false`. It is now left running and keeps its old
  values; a `reload_signal` or `reload_command` still runs, since that
  is not a restart.

- **Log compression could be steered at another file.** With
  `compress = true` and a log directory writable by the service's
  user, that user could plant a link at the temporary name
  `<path>.1.gz.tmp` and have zpinit change another file's timestamps
  or, on a host without `fs.protected_hardlinks`, overwrite it. The
  temporary file is now always created fresh and never followed.

## v0.10.0

### Added

- **`[log] dir` in `zpinit.toml` gives every service a log file.**
  With it set, a service that does not name its own destinations
  writes to `<dir>/<name>.log` and `<dir>/<name>.err.log` instead of
  the container's stdout/stderr. A service's own `[log]` table still
  wins, and an explicit `"inherit"` keeps a stream on the container's
  output.
- **`stderr = "stdout"` sends a service's stderr wherever its stdout
  goes.** Both streams land in one file (or on the container's
  stdout) in the order they were written. Works per service and as a
  default in `zpinit.toml`.

### Changed

- **Service log files are now rotated by size.** A log file above
  `max_size` (default 50MiB) is copied to `<path>.1` and truncated in
  place, keeping `backups` (default 10) older copies. Before, log
  files grew until something else rotated them. The service is not
  signaled or restarted; lines written in the instant of a rotation
  can be lost. If logrotate already manages these files, set
  `max_size = 0` under `[log]` in `zpinit.toml` to keep it in charge.
  Two opt-in additions: `max_age` also rotates a file a set time after
  its last rotation (for example `"24h"`), and `compress = true` gzips
  the rotated copies.
- **A relative path in a service's `[log]` is now a config error.** It
  used to pass `--check-config` and then fail every spawn.

## v0.9.1

### Fixed

- **Starting a service with `user` or `group` no longer hides PID 1
  from root in the container.** After the first such start,
  `/proc/1/environ` and `/proc/1/exe` could only be read with
  `CAP_SYS_PTRACE`, which a `docker exec` and the processes in a
  container do not have. Tools that look at PID 1 to find out what they
  run in then failed or warned (facter: `Unable to getenv for pid 1`),
  and only in containers that had such a service. PID 1 now stays as
  readable as it is before any service starts.

## v0.9.0

### Added

- **`zpctl cat NAME...` prints a service's config file.** Like
  `systemctl cat`: the source TOML under a `# PATH` header, so you can
  see what a service is configured to do without knowing which file
  `services/` resolves its name to. Works for `.disabled` services and
  for files skipped over a parse error. It shows the file as it is on
  disk; `zpctl reread` tells you whether that differs from what is
  running.

## v0.8.0

### Added

- **Machine mode: zpinit can be PID 1 of a microVM.** When zpinit is the
  kernel's own init (PID 1 in the initial PID namespace) it detects it
  and changes how it starts and ends: Ctrl+Alt+Del becomes a graceful
  stop, the machine ends with sync, a read-only root and `reboot`
  instead of an exit that would panic the kernel, a
  `zpinit: reset ...` line on the console tells the host why (with
  `oom=1` when the kernel's OOM killer ended the workload), a failed
  bringup parks the machine in a rescue mode, and an optional host-only
  exec listener on vsock replaces `docker exec` (sessions get `HOME`,
  `USER` and `LOGNAME` for the exec user, as a login shell expects).
  Inside the machine, busybox `reboot`, `halt` and `poweroff` are
  graceful stops, like `zpctl shutdown`. There is no flag; none of it
  can switch on in a container. See `docs/machine-mode.md`.
  The exec wire protocol is a public Go package,
  `github.com/0ploy/zpinit/execproto`, for host-side clients.

- **`--init` keeps zpinit resident above the CMD**, the way tini does
  (also `ZPINIT_INIT=1`). Wrap mode then forks the CMD instead of
  exec'ing it, reaps every orphan, forwards signals to the CMD's process
  group, turns SIGTERM/SIGINT/SIGQUIT into a graceful stop that
  SIGKILLs after `default_stop_timeout`, and exits with the CMD's status
  (128+N for a signal). The default stays exec.

- **`max_consecutive_crashes` per service.** Overrides the retry budget
  of 5 before a crash-looping service goes FATAL; `0` means never give
  up, like Docker's `--restart always`.

- **`pdeathsig = false` per service** lets a service survive a zpinit
  restart (by default the kernel kills supervised processes when zpinit
  dies). Meant for a host-side zpinit whose services must outlive an
  in-place upgrade; see `docs/security.md` for what it gives up.

- `stop_signal` and `reload_signal` accept every standard signal name
  (`PWR`, `SEGV`, `XCPU`, ...), not just the common ones.

### Fixed

- **Replicas lost `ZPINIT_REPLICA_INDEX` after a resource change.** A
  CPU or memory limit change (`docker update --cpus`, a Kubernetes
  in-place resize) stripped the index from every replica's env, so the
  next restart of a replicated or `replicas = "auto"` service ran
  without it. Apps that shard work or label logs by index now keep it.

- **A restart racing a shutdown could leave a service running
  unmanaged.** A `zpctl restart` or `zpctl reload` still stopping its
  service when the container got SIGTERM started the service again once
  the stop finished. The new process ran while its dependencies were
  being stopped and was killed with SIGKILL when zpinit exited. The
  restart is now refused once shutdown has begun.

- **A stray signal could kill zpinit.** `kill -SEGV 1`, `-TRAP`, `-ABRT`,
  `-ILL`, `-BUS`, `-FPE`, `-SYS` or `-STKFLT` from inside the container
  ended PID 1 (and so the container) with a Go crash dump. Every
  catchable signal is now caught for the life of the process.

- **A SIGTERM between entrypoint.d and the start of supervision was
  fatal.** In that window it killed zpinit outright instead of stopping
  it gracefully. Stop signals are now caught from startup and honoured
  in whichever phase they land.

### Changed

- **Services get their user's supplementary groups.** A service with
  `user = "app"` now runs with app's groups from `/etc/group`, as under
  `docker run --user` and supervisord; before, it had none, so access
  granted through a secondary group (a shared socket, a log directory)
  failed. A numeric `user` with no passwd entry is accepted and runs
  with gid 0 (or `group`) instead of failing to start.

- **The published image is based on Alpine 3.24** (was 3.20, which is
  past end of life). Only matters if you run `ghcr.io/0ploy/zpinit`
  itself; `COPY --from` of the binaries is unaffected.

- **The "not running as PID 1" warning is gone.** It fired under tini or
  systemd, where reaping is fine, and stayed silent in the case that is
  actually broken. zpinit now logs a factual `zpinit starting` line
  with `pid=N context=container|machine`; the guidance moved to
  `docs/troubleshooting.md`.

- The boot banner gains `context=container` (or `machine`) and, for
  `--init`, `init=fork`:
  `[zpinit 0.8.0] context=container mode=supervise services=4 cpu=8 memory=8GiB`.

## v0.7.1

### Added

- **`docs/troubleshooting.md`**, a symptom-indexed runbook for debugging
  a live container: wrong CPU/memory figures, EADDRINUSE crash loops,
  boot hanging on a readiness probe, a reload that appears to ignore a
  file, a service that will not die, `zpctl` connection failures, and
  the STOPPED-vs-EXITED-vs-FATAL distinction. Each entry says what to
  check and what to change. Linked from the README.

### Fixed

- **`zpctl shutdown` now tears down exactly like SIGTERM does.** It
  closed neither the control socket before teardown nor bounded the
  wait for the supervisor, so a service slow to stop could hold the
  container open with nothing logged, while the same shutdown triggered
  by a signal was closed and budgeted. Both paths now share one
  routine.

- **A service's environment could differ between otherwise identical
  boots.** Variables set only in a service's `[env]` were appended in
  Go map order, which is randomised per run. Harmless to the process,
  but it made `zpinit --plan` output non-reproducible and unusable for
  the CI boot-plan diffing the README suggests. The order is now
  stable; variables already inherited keep their existing position.

### Changed

- `zpctl` arguments containing whitespace or control characters are now
  rejected by the wire layer rather than only by the client. The wire is
  space-delimited and newline-terminated, so such an argument could
  otherwise be silently split or truncated into a different, valid
  command. No legal service name, replica target, or flag is affected.

- `zpctl status --verbose` no longer sorts the entries of
  `/proc/<pid>/fd` just to count them, which was an unnecessary
  allocation and sort per service row on a path that `--json` invites
  monitoring to poll.

- `zpinit --version` and `zpinit --doctor-quiet` are documented in the
  README; both already worked.

## v0.7.0

### Added

- **`[resources] poll_interval`** (default `15m`) sets the resource
  watcher's backstop re-detect interval. You should not need it:
  inotify catches every runtime-driven quota change in milliseconds.
  Shorten it only on a runtime whose cgroupfs accepts an inotify watch
  but never delivers events, where the backstop is the only trigger.

### Fixed

- **CPU and memory limits were misdetected as the host's in some
  container layouts.** zpinit assumed the cgroupfs mount root was the
  container's own cgroup. That holds under `--cgroupns=private`
  (Docker's default on cgroup v2) but not under `--cgroupns=host` (the
  default on cgroup v1 hosts), nor when the host's `/sys/fs/cgroup` is
  bind-mounted in, nor under some Kubernetes/CRI and LXC layouts. In
  those, no limit file was found and detection fell back to the host's
  `/proc` view: a container capped at 2 CPUs / 512 MB reported 8 CPUs /
  8.3 GB on the test host. `replicas = "auto"` scaled to the host's CPU
  count, and anything sizing itself from `ZPINIT_MEMORY_BYTES` or
  `ZPINIT_CPU_COUNT` was handed a budget it did not have.

  zpinit now resolves its own cgroup from `/proc/self/cgroup` and
  `/proc/self/mountinfo`. When that fails it says so at boot instead of
  reporting a plausible wrong number, and `zpinit --doctor` reports it
  (FAIL with a `replicas = "auto"` service present, WARN otherwise).
  Check the boot log after upgrading: a container that was silently
  over-scaling will now start the correct number of replicas.

- **`zpctl update` during container startup could leave a reload
  half-applied.** The control socket accepts connections slightly
  before the supervisor finishes initialising, and a reload that added
  a service in that window panicked internally; the handler recovered,
  so PID 1 survived, but the reload had already stopped services and
  committed the new config. Such a reload is now refused cleanly with
  "supervisor is not running yet" and changes nothing.

### Changed

- **The resource watcher only runs when a service needs it.** zpinit
  polled cgroup and `/proc` state every second in every container,
  whether or not anything consumed the result. It now starts that loop
  only for `replicas = "auto"` or a non-empty `reload_on_change`, its
  only two consumers, removing the largest thing zpinit did at idle on
  a densely packed host. A reload that adds the first such service
  still starts it; the boot log says which way the gate went.

  With the watcher off, `ZPINIT_CPU_COUNT`, `ZPINIT_CPU_QUOTA`, and
  `ZPINIT_MEMORY_BYTES` keep their boot-time values for the life of the
  container rather than refreshing on a later respawn. Services that
  need live values should set `reload_on_change`.

- **The resource watcher no longer polls; it waits on inotify.** When a
  service does need it, the watcher now sleeps on the cgroup limit
  files instead of re-detecting once a second, so an idle container
  costs no wakeups at all and a `docker update --cpus` or Kubernetes
  in-place resize is picked up in milliseconds instead of up to a
  second. A 15-minute backstop poll (`poll_interval`) still covers the
  cases inotify cannot see. Debounce behaviour (`scale_up_after` /
  `scale_down_after`) is unchanged, and off Linux the backstop carries
  the whole job as before. Wakes are rate-limited to one re-detection
  per 100 ms (deferred, never dropped) so a process with write access
  to cgroupfs cannot spin the watcher.

## v0.6.0

### Added

- **Agent Skill for AI coding assistants.** `npx skills add
  0ploy/zpinit` installs a skill (from `skills/zpinit/` in this repo)
  that teaches Claude Code and other skills-compatible agents what
  zpinit is, how to copy it into an image, the three modes, service
  TOML basics, and the `zpctl` workflow.

- **`on_boot_failure` keeps a container up when a service can't
  start.** A service that fails its initial boot still aborts zpinit
  with exit 1 by default, so an orchestrator sees a container that
  couldn't start. Set `on_boot_failure = "continue"` on a service and
  the failure is logged instead: it stays visible in `zpctl status`,
  the services behind it still boot, and zpinit keeps running so
  `docker exec` and `zpctl restart <service>` can repair a broken app
  in place. Aimed at dev images; leave the default in production.
  `zpinit --plan` now prints each service's resolved setting, so the
  choice is verifiable before deploy.

### Fixed

- **`zpctl restart` on the `exit_code_from` service no longer takes
  the container down.** Restarting or stopping the service named by
  `exit_code_from` was read as that service ending, so a routine
  `zpctl restart <service>` stopped every sibling and exited zpinit,
  killing the container seconds after the service had already come
  back up. Operator actions no longer count as the service ending;
  only an exit under a policy that doesn't restart it, or crash-looping
  to `FATAL`, still exits the container with that service's code. Use
  `zpctl shutdown` to end the container on purpose.

## v0.5.5

### Fixed

- **Services can no longer be spawned into a shutdown.** A reload
  boot, autoscale commit, or `zpctl start` that landed while zpinit
  was tearing down could spawn a child after its service group had
  already been stopped; nothing stopped it again and it was
  hard-killed when PID 1 exited, skipping its graceful stop. All
  mutating operations are now refused once shutdown begins (`zpctl`
  reports "supervisor is shutting down"), and the control socket
  closes as soon as the shutdown signal arrives. Also removes a rare
  crash window when a resource change coincided with shutdown.

- **Config validation catches more values that explode at runtime.**
  Negative durations (`stop_timeout = "-5s"`, `boot_timeout = "-1s"`
  and friends) previously passed `--check-config` and then caused
  instant SIGKILL escalation or guaranteed boot failures; they are
  now rejected at load. An explicit `replicas = 0` was silently
  coerced to one running copy; it is now an error (park a service by
  renaming its file to `*.disabled`). Absurdly large byte sizes
  (`reserve_memory = "20000000000GiB"`) no longer wrap to garbage.
  When `exit_code_from` points at a service whose own file failed to
  parse, the error now names the skipped file instead of claiming
  the service is unknown.

- **A `zpctl start` racing a service removal can no longer leak an
  unmanaged process.** A start arriving while a reload or scale-down
  was stopping that service could respawn the child just before it
  was deregistered, leaving a live process under PID 1 with no
  restart policy and no `zpctl` handle. Starts against a service
  being removed are now refused with "service is being removed".

- **Reload teardown and pipeline ordering fixes.** Deleting several
  services in one reload now stops them in reverse filename order
  (dependents drain before their dependencies), matching shutdown.
  A service removed by a follow-up reload before it had booted no
  longer stalls the boot queue for a full `boot_timeout`. And
  `zpctl update NAME` after renaming a service's file now stops the
  old copy instead of leaving two services with the same name.

- **A new service file can no longer silently duplicate a running
  service's name.** If a running service's file breaks (it is kept
  running by design) and a new file claims the same service name,
  the reload now refuses the new file with a clear error instead of
  registering an ambiguous duplicate that `zpctl` targets and
  `exit_code_from` resolve unpredictably.

- **`zpctl tail --follow` streams whole lines and survives every
  rotation mode.** A writer caught mid-line no longer has its line
  delivered as two pieces; a single log line over 64KiB (large JSON
  events) no longer kills the client with a misleading "unreachable"
  error (it is split into chunks); and logrotate's `copytruncate`
  mode no longer wedges the follow into permanent silence.

- **Auto-scaled services behave identically at every replica count.**
  A `replicas = "auto"` service that resolved to one replica got no
  `ZPINIT_REPLICA_INDEX` and kept a literal `{index}` in its log
  path; after scaling up, replica 0 stayed the odd one out. Auto
  services now always get the replica env and `{index}` expansion,
  as documented. Static `replicas = 1` services are unaffected.

- **CPU detection honors `--cpuset-cpus`.** A container pinned to
  specific cores without a CFS quota (`--cpuset-cpus=0-3` and no
  `--cpus`) previously reported the host's full core count in
  `ZPINIT_CPU_COUNT`, overshooting `replicas = "auto"` targets. The
  cpuset now participates in the min across detection sources.

- **Wrapped CMDs resolve through the provisioned PATH and fail with
  shell-style exit codes.** A `PATH` exported from `entrypoint.d`
  via `/run/zpinit/env` now affects how the CMD binary is found, and
  an exec failure returns 126 (found but not runnable) / 127 (not
  found) instead of a generic 1.

- **`zpctl` edge-case robustness.** A daemon that accepts a
  `tail --follow` connection but wedges before responding no longer
  hangs the client forever; a server crash mid-stream can no longer
  be mistaken for a clean end of stream; and arguments containing
  whitespace are rejected locally instead of being silently re-split
  by the wire protocol.

- **Autoscale can no longer corrupt the replica set when it races a
  config reload.** A reload restarting or removing an auto-scaled
  service in the window between the scaler planning a rebalance and
  applying it could register stale-spec replicas with duplicate
  replica indices; the extra replicas served traffic indefinitely
  because index-based scale-down could never select them. Scale
  actions now re-validate against the live config before applying,
  and new replicas take the lowest free index instead of assuming a
  gap-free sequence.

- **`docker stop` during entrypoint.d now aborts provisioning
  promptly and honestly.** Previously each remaining script was
  still started (and immediately signaled), serially burning the
  stop grace period, and a script that trapped SIGTERM and exited 0
  let the boot carry on in a container that was told to stop. A
  timed-out script that exits 0 after SIGTERM also counted as
  success, so `entrypoint_on_failure = "fail"` never fired; timeouts
  are now failures regardless of the script's exit code.

- **A config reload during initial boot can no longer kill the
  container.** `zpctl update` or SIGHUP removing a service that the
  boot sequence had not reached yet made boot fail on the stale
  entry and exit the whole container with code 1. Removed services
  are now skipped during boot, and reload-added services wait until
  initial boot finishes before booting themselves, preserving the
  boot-order guarantee.

- **SIGQUIT now shuts down gracefully; SIGUSR1/SIGUSR2 no longer
  kill the container.** `docker kill -s QUIT` (the supervisord habit
  for graceful shutdown) previously hit the Go runtime default: a
  goroutine dump and immediate death with every service hard-killed.
  It now behaves exactly like SIGTERM. Stray SIGUSR1/SIGUSR2 are
  discarded instead of fatal, and a SIGHUP arriving while
  entrypoint.d scripts are still running is ignored instead of
  killing PID 1 mid-provisioning.

- **`replicas = "auto"` now honors the 64-replica safety cap.** The
  documented fork-bomb guard was only enforced for static replica
  counts; an auto service without `replicas_max` in a container
  without a CPU quota on a large host (96+ cores) booted one replica
  per host core. Auto targets are now clamped to 64, and a
  `replicas_min` above the cap is rejected at config load instead of
  being silently reduced.

- **Fast-finishing one-off workers no longer fail container
  startup.** A `restart = "never"` service (the documented pattern
  for migrations and one-off tasks) that exited cleanly within
  milliseconds could be seen by the boot sequence as "stopped before
  boot completed", failing the whole container with exit 1 instead
  of propagating the worker's exit code. Whether a fast one-off
  booted or killed the container was a scheduling coin flip; a clean
  early exit now counts as a successful boot. Crashes (non-zero
  exit) during boot still fail as before.

- **`zpctl tail --follow` no longer leaks resources in PID 1.** A
  follower that disconnected while the tailed log was idle was never
  noticed; the server kept its stream goroutine and file descriptors
  alive until shutdown, and repeated follows (cron wrappers, watchdog
  scripts) could exhaust PID 1's descriptor limit over weeks of
  uptime. Disconnects now end the stream within milliseconds. A
  second leak of one log descriptor per follow that spanned a log
  rotation is fixed as well.

## v0.5.4

### Fixed

- **supervisord `name:*` targets now work against an already-running
  zpinit.** The `group:process` translation added in v0.5.3 ran inside
  the daemon, so it only took effect once a container was recreated
  with the new PID 1; existing containers still rejected
  `zpctl stop worker:*` until then. Translation now happens in `zpctl`
  itself, before the request is sent, so an updated `zpctl` honors
  `worker:*` against any running daemon version. No need to recreate
  long-lived containers to pick up the compatibility shim.

## v0.5.3

### Added

- **`zpctl` accepts supervisord `group:process` targets.** `restart
  worker:*` (and `worker:worker`) now selects every replica of
  `worker`, and `worker:worker_N` selects replica `N`, alongside the
  native `worker` and `worker/N` forms. An unrecognized process suffix
  is rejected with a clear error rather than silently restarting the
  whole group.

## v0.5.2

### Changed

- **zpinit now respects the container's CPU limit for its own
  scheduling.** Built on Go 1.26, the supervisor's runtime sizes
  `GOMAXPROCS` from the cgroup CPU quota instead of the host core
  count, so a PID 1 pinned to 1-2 CPUs no longer spins up dozens of
  scheduler threads. No configuration change; purely lower overhead in
  constrained containers. This is separate from the per-service CPU
  budget zpinit already exposes to children via `ZPINIT_CPU_*`.

### Fixed

- **`zpinit --doctor` no longer hangs on a misconfigured runtime.** The
  Node/Bun/Deno `--version` probes now time out after 5 seconds and
  report a warning, instead of blocking the audit indefinitely when a
  service's `command[0]` points at a binary that never exits.

## v0.5.1

### Fixed

- **One malformed service file no longer takes down the whole
  directory.** Service files are now parsed and validated
  independently: a file with a stray `replicas = ""`, an unknown key,
  or any other parse/validation error is skipped with its exact error
  while every other valid service still loads. Previously a single bad
  file aborted the entire load, so unrelated, healthy services failed
  to start and `zpctl update` / `reread` refused the whole batch.
  Daemon boot and SIGHUP log the skipped file and continue (a typo
  never crashes PID 1); `zpctl update`, `update NAME`, `reread`,
  `--check-config`, `plan`, and `doctor` report each skipped file and
  exit non-zero so Puppet/CI notice. On `update`, a service whose file
  just became unparseable keeps running with its last-good config
  instead of being torn down. Whole-config errors (bad `zpinit.toml`,
  name collisions, `exit_code_from` to a missing service) stay fatal.

## v0.5.0

### Features

- **`zpctl status --json` for machine consumers.** Emits one compact
  JSON object per line (NDJSON), one per replica, with `name`,
  `service`, `replica_index`, `state`, `pid`, `uptime_seconds`,
  `total_spawns`, and `last_exit`. Add `--verbose` to include the
  `/proc` fields (`rss_bytes`, `cpu_seconds`, `fds`) for live
  processes. Tools no longer have to parse the fixed-width human
  columns; plain `--json` stays lock-only and cheap to poll.

- **`zpctl start --wait` / `restart --wait` block until ready.** The
  command returns only once the service is `RUNNING` with its
  `[ready]` probe passed, or it reaches a terminal/FATAL state (which
  exits non-zero). A service that crash-loops to FATAL no longer
  reports success, so a deploy or provisioning step doesn't mistake
  "spawned" for "converged". Bounded by `boot_timeout` and the
  probe's `timeout`.

- **`zpctl resolve NAME` locates a service's source file.** Prints the
  absolute TOML path and whether the service is currently enabled, as
  one JSON line. It scans the services dir fresh so it also resolves
  files parked with the `.disabled` convention, which the running
  config doesn't know about. Lets external tooling find the file
  without reimplementing name resolution.

- **`zpctl update NAME [NAME...]` scopes a reload to named services.**
  Applies only those services' add/remove/restart actions, so toggling
  one service can't incidentally start or stop unrelated services
  whose files changed out of band. Global `[env]` changes are deferred
  (they would restart every reloadable service); run `zpctl update`
  with no arguments to apply them.

- **`ZPINIT_SOCKET` selects the control socket for `zpctl`.**
  Precedence is `--socket PATH`, then `ZPINIT_SOCKET`, then
  `/run/zpinit.sock`. A tool that shells out to `zpctl` repeatedly can
  set it once instead of threading `--socket` through every call.

### Changes

- **Stable `zpctl` exit codes.** `0` success, `1` operation failed,
  `2` daemon unreachable, `3` unknown service. Unknown-service errors
  now return `3` (previously `1`), so a machine consumer can treat a
  missing service as stopped/absent rather than a hard failure. The
  other codes are unchanged.

## v0.4.0

### Features

- **`zpctl ready` reports stack readiness.** Exits 0 iff every
  selected service is `RUNNING` and either has no `[ready]` probe
  or has passed it; non-zero with per-service reasons in the body
  otherwise. The check schedulers, healthchecks, and CI deploys
  reach for without zpinit having to grow an HTTP endpoint.

- **`zpctl status --verbose` enriches status rows.** Each line
  picks up `rss`, `cpu` time, `fds`, lifetime `spawns`, and
  last-exit reason from `/proc`. Pure read; this is a human-
  driven command, not a polling target. Linux only (non-linux
  builds emit the row without the `/proc`-derived fields).

- **`zpctl tail --follow` streams new log lines.** Keeps the
  connection open and emits body lines as they're appended,
  including across logrotate-style file rotation (detected via
  inode change). Ctrl-C or any client disconnect ends the stream
  cleanly. The control protocol gained a small streaming
  extension (`WriteStatusLine` / `WriteBodyLine` / `WriteEnd` on
  the server side, `ReadStatusLine` / `ReadBodyLine` on the
  client side) so new long-running verbs can reuse the shape.

- **`zpinit --plan` prints the resolved boot plan.** Loads the
  config, detects the CPU/memory budget, resolves
  `replicas = "auto"` against the current snapshot, expands per-
  replica log paths, and writes a human-readable plan to stdout.
  No exec, no spawn, no entrypoint.d execution. CI scripts can
  diff this output across image versions to catch unexpected
  boot-plan drift; operators learning a new config get one
  authoritative view of what would actually happen.

- **Boot banner.** zpinit now prints one stderr line before
  dispatch:
  `[zpinit 0.4.0] mode=supervise services=4 cpu=8 memory=8GiB`
  Mode 1 (wrap) shows `argv=` instead of `services=`. Set
  `ZPINIT_NO_BANNER=1` to suppress.

- **Service files starting with `.` or ending in `.disabled` are
  skipped.** Mirrors the `entrypoint.d/` hidden/disabled
  convention. Operators can park a service out of rotation with
  `mv 20_worker.toml 20_worker.toml.disabled` and editor swap
  files (`.foo.toml.swp`-style) no longer surprise `zpctl
  reread` mid-edit.

- **Backoff has ±10% per-replica jitter.** Replicas of a service
  that crash together (e.g. their shared upstream went down) no
  longer synchronize their retry pulses on the doubling backoff
  schedule, which used to thunder-herd the recovering dependency
  on every retry. Each replica's jitter sequence is deterministic
  (seeded from its replica index), so logs and reproductions stay
  predictable.

### Bug Fixes

- **`zpctl reload` surfaces non-zero `reload_command` exits.**
  A `reload_command` exiting non-zero (bad nginx config, missing
  file, etc.) was previously logged only, with `zpctl` reporting
  success. CI pipelines running `zpctl reload svc &&
  deploy_next_step` therefore advanced even on broken reloads.
  The reload now returns a per-target error like `svc:
  reload_command exited 1 (service still running)` and the wire
  response sets a non-zero exit. The supervised service itself is
  unaffected (it was never stopped); the error text says so.

- **`zpctl reload` and `zpctl restart` body lines reflect actual
  per-target outcome.** Multi-target restart no longer drops N-1
  errors onto the floor when several services fail in the same
  call; every per-target failure now appears in the status-line
  message via `errors.Join`, and the per-target body line says
  whether that runner reloaded cleanly or which step failed.

- **Status output is tear-free.** `zpctl status` used to read each
  runner's state, PID, uptime, and crash count under four separate
  locks. Under load that could produce snapshots like `RUNNING
  pid 0` for an instant during a crash-restart cycle. A single
  `Runner.Snapshot()` accessor now collects every status field
  under one critical section.

- **Reload diff returned by `update`/SIGHUP matches what was
  applied.** Previously `cmdUpdate` computed the diff once for the
  response and `Reload` recomputed it internally; a concurrent
  reload between those two walks could cause the displayed diff
  and the applied diff to disagree. `Orchestrator.Reload` now
  returns the diff it actually applied, and the response renders
  from that.

- **Reload-on-change goroutines join the supervisor wait group.**
  A SIGTERM that arrived during a long-running `reload_command`
  could return from `Orchestrator.Run` while a reload-on-change
  goroutine was still spawning children. The detached goroutine
  is now tracked in `o.wg`, so cleanup waits for it to bail out
  (the goroutine respects the parent context cancellation, so
  shutdown is still bounded).

- **`servicesEqual` ignores nil-vs-empty noise.** Cosmetic TOML
  edits (`env = {}` vs no `env` key, `reloadable = true` vs no
  key, `reload_on_change = []` vs no key) used to trigger phantom
  restarts on reload because `reflect.DeepEqual` treats nil and
  empty as unequal. The diff now normalizes those shapes before
  comparing, so only semantic changes restart services.

- **`removeServiceGroup` is O(N+K) instead of O(N*K).** Removing
  K runners from a registry of N used to walk the registry once
  per victim. Single-pass filter with a removeSet now does the
  job in one walk regardless of K. Negligible on small configs;
  meaningful if `MaxReplicas` ever grows.

- **`dispatchBudget` no longer over-budgets `reload`.** A
  `reload` verb with `reload_signal` configured finishes in
  microseconds (it's a `kill(2)`), but the control connection
  used to stay open with a full `stop_timeout`-shaped deadline
  per target. The budget now picks the right per-verb shape:
  skip stop budget for `reload_signal`, use
  `reload_command_timeout` for `reload_command`, full stop budget
  for everything else.

- **`Watcher.Subscribe` returns a cleanup function.** Repeated
  subscriptions (e.g. tests, or future code paths that
  re-subscribe per reload) used to leak channel entries because
  `w.subs` was append-only. Mirrors the `Runner.Observe` pattern.

- **`zpinit doctor` warns when `[ready].command` matches the
  service's main command.** Common copy-paste mistake; the probe
  then runs the entire service binary on every interval and
  either "succeeds" trivially or fails for orthogonal reasons.
  Flagged as a WARN so legitimate self-test invocations aren't
  blocked.

- **`Runner.NewRunnerForReplica` makes the spec/cfg distinction
  explicit.** Per-replica runners need `cfg` (rewritten log path,
  ZPINIT_REPLICA_INDEX env) for spawn and an unmodified `spec`
  for diff equality. Callers used to assign `r.spec` by hand
  after `NewRunner`; the new constructor takes both up front so
  the relationship can't be set wrong.

### Tests

- **CI runs `go test -race`.** The v0.3.1 review surfaced two
  data races and the fixes landed without a CI guard. Both
  unit and integration jobs now run with `-race -count=1` so a
  future regression in the watcher/reload/scale fan-out gets
  caught before merge rather than after.

## v0.3.1

### Bug Fixes

- **Watcher-driven autoscale no longer races with `Reload`.** A
  resource-watcher commit could overlap a SIGHUP or `zpctl update`,
  letting `Reload` overwrite the scaler's freshly-computed
  `Replicas.N` with the stale disk-loaded value (and vice versa
  depending on which goroutine won the lock race). `OnResourceChange`
  now holds `reloadMu` across the `SetResourceEnv →
  SetCurrentSnapshot → scaleAutoServices` triad so the two paths
  serialize cleanly.

- **Readiness-probe env no longer races the resource watcher.** The
  orchestrator's boot paths (initial boot and reload-boot) used to
  read a runner's `baseEnv` slice directly while
  `SetResourceEnv` could be writing it from the watcher fan-out — a
  data race in the strict Go memory-model sense that `go test -race`
  would flag. A new `Runner.BaseEnv()` accessor takes the runner's
  mutex; the two boot paths now go through it.

- **`boot_timeout` is now per-service at initial boot.** Previously
  the initial boot phase shared one `context.WithTimeout` across
  every service, so a service that legitimately took 50 s of a 60 s
  budget left the remaining services with 10 s combined to finish
  their readiness probes. Each service now gets its own fresh
  `boot_timeout`, matching reload-boot and the contract documented
  in CLAUDE.md.

- **`zpctl restart all` and friends parallelize within filename
  groups.** Stop / start / restart now process consecutive
  same-filename targets in parallel (matching `stopAll`'s
  parallel-within-group / serial-between-groups schedule), so
  `zpctl restart all` on a service with `replicas = 64` finishes
  in one `stop_timeout` instead of 64. Cross-service ordering is
  preserved.

- **Control-socket dispatch budget no longer over-counts replicas.**
  The deadline `handleConn` puts on a `restart all` / `stop all`
  connection used to grow linearly with each replica; with
  `replicas = 64` the daemon-side handler kept the socket open for
  tens of minutes after the client gave up. Budget is now per
  filename group, matching the actual parallel-within-group
  execution shape.

- **Manual `zpctl start` during backoff resets the crash budget.**
  Previously the crash counter survived a manual override, so
  repeatedly running `start` on a flapping service could fast-track
  it to FATAL even when the operator's intent was "fresh attempt."

## v0.3.0

### Features

- **`replicas = "auto"` lets zpinit track the detected CPU count.**
  At boot the replica count is set to the natural CPU budget; every
  debounced resource commit thereafter rebalances the runner set
  (add replicas in filename order, drop highest-indexed on scale
  down). Optional `replicas_min` and `replicas_max` clamp the
  count, with `replicas_min` doubling as a floor that can push the
  count *above* the natural CPU value for I/O-bound queue workers
  ("16 sidekiqs on a 2-CPU box"). `replicas = "auto"` implies
  `reload_on_change = ["cpu", "memory"]` so the surviving replicas
  also pick up the new env on the next spawn; set
  `reload_on_change = []` to opt out for stateless workers.
  `docker update --cpus N` (or Kubernetes in-place pod resize) now
  rescales the live workload without operator intervention.

- **Resource limit changes now trigger live reload.** A background
  watcher polls cgroup state once a second and commits a delta
  (after `scale_up_after` / `scale_down_after` debounce, defaults
  5 s / 30 s) when the exposed `ZPINIT_CPU_COUNT` or
  `ZPINIT_MEMORY_BYTES` value moves. New per-service
  `reload_on_change = ["cpu", "memory"]` opts in: zpinit fans out
  the configured reload action (signal, command, or full restart)
  to every subscriber whose dimensions intersect the change. Lets
  `docker update --cpus N` (or Kubernetes in-place pod resize)
  propagate to live workloads without operator intervention.
  Sub-integer quota wobble that doesn't move the integer floor is
  intentionally invisible.

- **`zpctl reload <service>` performs in-place reload.** A new
  per-service `reload_signal` (e.g. `"HUP"`) sends the configured
  signal to the running process group; `reload_command` (e.g.
  `["/usr/sbin/nginx", "-s", "reload"]`) runs a one-shot that talks
  to the live process via its own IPC. Neither set means `zpctl
  reload` falls back to a stop+start cycle, so operators get one
  verb that does the right thing per service. Mutually exclusive;
  `--check-config` rejects both at once. `zpctl reload` with no
  arguments stays a backwards-compatible alias for `update` (config
  reread + apply).

- **Detected CPU and memory budget now exposed to every service.**
  At boot, zpinit reads cgroup v2 / v1 and `/proc` (taking the min
  of all sources) and injects `ZPINIT_CPU_COUNT`, `ZPINIT_CPU_QUOTA`,
  and `ZPINIT_MEMORY_BYTES` into the wrapped CMD's env or every
  supervised service's env. nginx wrappers can map onto
  `worker_processes`, the JVM onto `-Xmx`, a clustering shim onto
  fork count. The optional `[resources]` block in `zpinit.toml`
  subtracts a reservation (`reserve_cpu`, `reserve_memory`) before
  children see the numbers, so master processes or sidecars keep
  their headroom. Detection is one-shot at boot for this release;
  live updates land in a follow-up.

### Security

- **`ZPINIT_CPU_COUNT`, `ZPINIT_CPU_QUOTA`, and `ZPINIT_MEMORY_BYTES`
  are reserved.** Setting any of them in a globals or per-service
  `[env]` table is now a config-load error so an operator override
  cannot shadow the detected values.

## v0.2.0

### Features

- **`replicas = N` runs N supervised copies of a service.** Each
  replica is a first-class Runner with its own PID, crash budget,
  and `<name>/<index>` row in `zpctl status`. Replicas share the
  log file by default; opt in to per-replica files with `{index}`
  in the path. `ZPINIT_REPLICA_INDEX` is injected into env. zpctl
  bare-name fans out; `svc/N` targets one. Listener workloads share
  a port via `reusePort` (Node >= 22.12.0, Bun, Deno); see the
  README's "Node.js clustering" section.

- **`zpinit --doctor` pre-flight environment audit.** Read-only
  superset of `--check-config`: validates services, resolves each
  `command[0]` on PATH or as an absolute path, reports
  Node/Bun/Deno versions, warns when a service with `replicas > 1`
  uses a node binary below the 22.12.0 reusePort floor, and reports
  whether a zpinit instance is already on the socket. Exits 0/1/2
  for OK/FAIL/WARN-only; `--doctor-quiet` suppresses OK rows.

### Security

- **`ZPINIT_REPLICA_INDEX` is reserved.** Setting this key in any
  `[env]` table is now a config-load error: an operator override
  would shadow every replica's identity with one static value,
  breaking sharding and log attribution.

### Bug Fixes

- **Boot no longer hangs when a child wedges in uninterruptible
  kernel sleep.** `entrypoint.runOne` and the readiness prober both
  blocked indefinitely on the child's reap channel after SIGKILL; a
  `D`-state child (wedged NFS, broken FUSE) cannot be killed until
  its syscall completes. Both sites now cap the post-kill wait at
  5s.

- **`exit_code_from` retarget on reload no longer risks shutting
  the supervisor down for the wrong service.** Canceling the old
  watcher did not synchronize with its progress; if the old target
  reached terminal state during the reload, the stale goroutine
  could fire shutdown. Watcher installations now carry a generation
  counter and re-check it under the lock before firing.

- **`zpctl tail` no longer emits a leading partial log line.** The
  8KB window almost always starts mid-line; the leading fragment is
  now trimmed at the first newline when the window starts past
  offset 0.

- **Replica shutdown no longer scales linearly with replica count.**
  `stopAll` and reload remove/restart now signal all replicas of one
  filename in parallel (within-group) while preserving reverse
  filename order between groups. `replicas = 64` with a stuck
  service no longer burns ~16 min of shutdown budget.
  `ShutdownBudget` counts one `(stop_timeout + reapGrace)` per
  logical service.

## v0.1.2

### Features

- **Empty config + no CMD now stays alive in supervise mode.**
  Previously bailed with `nothing to do`. zpinit now enters
  supervise mode with zero runners so an operator can drop service
  files into `/etc/zpinit/services/` and bring them up with `zpctl
  reread` / `update` (or SIGHUP). Boot log says `no services
  configured; control socket up, waiting for reload`.

- **Published image is now a playground.** `docker run -it
  ghcr.io/0ploy/zpinit` starts zpinit as PID 1 with no services so
  you can `docker exec` in, install software, and try the supervisor
  live. `bash` and `curl` are pre-installed. Binary-delivery use
  (`COPY --from=…`) is unchanged: the layer copy ignores the new
  `ENTRYPOINT` and the extra apk packages.

- **`zpctl update` now prints what it actually did.** Previously
  responded with a bare `ok`. Now emits the same per-service lines
  as `reread`, in past tense: `+ nginx (started)`, `~ php-fpm
  (restarted)`, `- old-worker (stopped)`, or `no changes`.

- **zpinit auto-creates `/etc/zpinit/services/` and
  `/etc/zpinit/entrypoint.d/` on boot.** A fresh image no longer
  needs operators to mkdir the layout first. Skipped when `--config`
  is passed explicitly so a typo still fails loud.

## v0.1.1

### Bug Fixes

- **`zpinit` no longer requires `/etc/zpinit/` to exist for wrap
  mode.** When `--config` is not passed explicitly and the default
  dir is missing, zpinit now logs `no config dir; running with
  built-in defaults` and execs the CMD. An explicit `--config` to a
  missing path is still a hard error.

- **`zpctl help` (and `--help` / `-h`) prints local usage without
  dialing the daemon.** Previously dialed unconditionally and failed
  with `connect: no such file or directory` in pre-zpinit shells.
  The three help variants now answer locally and exit 0.

- **Auto-create the parent directory of `[log].stdout` /
  `[log].stderr` at spawn time.** Previously a config like
  `stdout = "/var/log/zpinit/foo.out"` failed to spawn unless the
  operator shipped a per-image `mklogdir.sh`. zpinit now
  `MkdirAll`s the parent (mode 0755) just before opening. Only
  paths the operator named in `[log]` are ever mkdir'd, and the
  `O_NOFOLLOW` leaf check still gates the open.

## v0.1.0

Initial release.

### Three-mode supervisor in one static binary

zpinit covers what supervisord, tini, and per-image
`docker-entrypoint.sh` do today, with one mental model:

- **Single-process mode.** No `services/`, CMD provided. zpinit
  validates config, then `syscall.Exec`s the CMD; zpinit is gone
  after the exec and the CMD becomes PID 1.
- **Setup-then-run mode.** Same as above, plus `entrypoint.d/`
  scripts run in lexicographic order before the exec. Per-script
  timeouts, zombies drained between steps, optional
  `entrypoint_on_failure = "continue"`. Scripts can write to
  `/run/zpinit/env` to hand variables forward.
- **Manage-services mode.** No CMD. zpinit reads
  `/etc/zpinit/services/*.toml`, starts each service in filename
  order with optional readiness probes gating the next, supervises
  restarts with backoff, and stays around as PID 1.

The mode is decided by whether a CMD is supplied; one image gets all
three uses without rebuilds.

### PID-1 essentials

- Single `wait4(-1, WNOHANG)` reaper loop dispatched by PID to
  per-service exit channels (tini's pattern); fast-dying child
  registration is race-free via spawn-tracked mutex.
- SIGTERM/SIGINT forwarded to children, SIGHUP triggers config
  reload, signals coalesced and serialized.
- Graceful shutdown stops services in reverse filename order with
  per-service SIGKILL escalation; the wait budget is recomputed at
  signal time so reload-added services or bumped `stop_timeout`s
  are always covered.

### Configuration

- TOML schema for globals and per-service `services/*.toml`. No env
  interpolation, no priority numbers, no dependency graphs: ordering
  is filename order plus readiness.
- `--check-config` validates the whole tree in one pass and prints
  all errors at once.
- `[env]` injects variables into the CMD or service without
  polluting container env (invisible to `docker exec`).
- `[globals.env]` is a fleet-wide default applied to all services;
  reloadable.
- Per-service `[ready]` probe gates the next service in filename
  order until it exits 0.
- Per-service `[log]` redirects stdout/stderr at spawn time.
  `inherit` (default) passes container FDs; a path opens with
  `O_APPEND|O_NOFOLLOW`.

### Reload without restart

`SIGHUP` (or `zpctl update`) re-reads the config, diffs against the
running set, and applies in filename order:

- New file: start.
- Removed file: graceful stop.
- Changed content: restart (unless `reloadable = false`).
- Renamed file: remove + add.
- Changed `[globals.env]`: every reloadable service is restarted.

`zpctl reread` previews the diff without applying.

### `zpctl` operator client

Talks to zpinit over `/run/zpinit.sock`. State names match
supervisorctl so existing muscle memory transfers.

```
zpctl status [service]
zpctl start | stop | restart [service]
zpctl signal <service> <SIG>
zpctl pid [service]
zpctl tail <service>
zpctl update | reread
zpctl shutdown
zpctl help
```

### Security posture

- Control socket bound under `umask 0o077`, then `chmod 0600` — no
  window where the socket has looser perms.
- Every accepted connection gated by `SO_PEERCRED`: peer UID must
  equal the daemon's effective UID. Non-root processes can't use
  zpctl even with filesystem access.
- Service log files open with `O_NOFOLLOW`; symlinked leaves
  rejected so a planted symlink cannot redirect writes.
- Wire-protocol responses sanitize CR/LF and lone-`.` lines so
  service-controlled log content cannot split frames.

### Build, release, and distribution

- Linux-only static binaries: `zpinit` and `zpctl`, amd64 and arm64.
- Multiarch image at `ghcr.io/0ploy/zpinit` tagged `:latest`,
  `:vX.Y.Z`, `:vX.Y`. Alpine-based, usable for `COPY --from=…` and
  for `docker run --rm -it … sh` standalone use.
- CI runs `go test`, `go vet`, `gofmt`, integration tests, and a
  `make build` version-string smoke test.
- Release workflow on `v*` tags: builds binaries + checksums, pushes
  the multiarch image, and assembles the release body from this
  file's latest section.
- All GitHub Actions in both workflows pinned to commit SHAs (not
  tags) so a compromised upstream cannot inject code into our
  pipeline.

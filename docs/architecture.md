# Architecture

A single static Go binary, CGO disabled, built with `-trimpath`. ~3 MB.
Linux-only in production (uses `Pdeathsig`, `Setpgid`, `/proc`); macOS
dev compiles via build tags but doesn't exercise PID-1 paths.

## Packages

| Package                | Role                                                                                           |
| ---------------------- | ---------------------------------------------------------------------------------------------- |
| `cmd/zpinit`           | Supervisor binary. Mode detection, signal loop, dispatch.                                      |
| `cmd/zpctl`            | Thin control client.                                                                           |
| `internal/config`      | TOML loading, defaults, validation, `--check-config`.                                          |
| `internal/entrypoint`  | `entrypoint.d/` runner, env-file propagation.                                                  |
| `internal/reaper`      | Centralized `wait4(-1, WNOHANG)` loop with PID dispatch.                                       |
| `internal/service`     | Process spawn with SysProcAttr, credentials, log destinations.                                 |
| `internal/supervisor`  | Per-service state machine, orchestrator (boot, readiness, reload, shutdown), control server.  |
| `internal/logrotate`   | Copy-and-truncate rotation of service log files by size and age, optional gzip.                |
| `internal/ctlproto`    | Wire protocol between zpinit and zpctl, and the command reference both print as help.          |
| `internal/handover`    | What one zpinit image passes to the next across an in-place upgrade: the state document and the descriptors that cross `execve`. |
| `internal/resources`   | cgroup v1/v2 + /proc CPU/memory detection. Produces the `ZPINIT_CPU_*`/`ZPINIT_MEMORY_BYTES` env vars. |

## Per-service state machine

```
pending → starting → running → stopping → stopped
                 ↘ backoff ↗
                 ↘ fatal
```

Backoff doubles from `backoff_initial` to `backoff_max`, resets after
the service stays up for `backoff_reset_after`, and gives up after
`max_consecutive_crashes` consecutive crashes (default 5; `0` never
gives up) with FATAL.

## Boot sequence

1. **entrypoint.d/** runs serially in filename order, each with
   `entrypoint_script_timeout` applied. A non-zero exit is fatal
   unless `entrypoint_on_failure = "continue"`. Scripts can append
   `key=value` to `/run/zpinit/env` to propagate env to services.
2. **Mode detection.** If `flag.Args()` is non-empty after zpinit
   parses its own flags, a CMD was provided: zpinit `syscall.Exec`s
   it as PID 1 and ignores `services/`. With `--init` (or
   `ZPINIT_INIT=1`, and always in machine mode) it forks the CMD
   instead and stays resident above it; see "Resident wrap" below.
3. **Resource detection.** `internal/resources` resolves this
   process's own cgroup directory from `/proc/self/cgroup` +
   `/proc/self/mountinfo` (the cgroupfs mount root is only the
   container's cgroup under `--cgroupns=private`), then reads cgroup
   v2 / v1 and `/proc`, taking the min of all sources. A failed
   resolution sets `Snapshot.CgroupResolved = false`, which warns at
   boot and is a `--doctor` finding: the numbers may be the host's. Reservations from
   `[resources]` are subtracted (a `reserve_memory` that would use up
   the whole memory limit is not applied and warns instead, because 0
   means "unlimited"); the result is exported as
   `ZPINIT_CPU_COUNT`, `ZPINIT_CPU_QUOTA`, and `ZPINIT_MEMORY_BYTES`
   at the top of the env precedence chain so neither container env
   nor entrypoint scripts can shadow the detected values. Validation
   rejects the keys in any operator `[env]` table. When some service
   needs it (see Live resource watcher), a watcher keeps polling after
   boot and commits debounced deltas (env updates,
   `reload_on_change` fanout, `replicas = "auto"` rebalancing);
   otherwise the detected values are fixed for the container's life.
   The `[resources]` reservation values themselves are read once at
   boot; changing them requires a container restart.
4. **Service boot.** In supervise mode, services start in filename
   order. Each readiness probe blocks the next service's start.
   `boot_timeout` is a per-service budget: each service gets its own
   window, so a legitimately slow first service cannot starve later
   services of their probe time. A service that does not come up
   inside its window (or dies before it is ready) fails boot, which
   tears everything down and exits 1, so an orchestrator sees a
   container that could not start. Per-service
   `on_boot_failure = "continue"` opts out: the failure is logged, the
   service is left in whatever state it reached and stays visible in
   `zpctl status`, later services still boot, and PID 1 keeps running.
   Only initial boot consults it; a reload-added service that fails to
   boot has never been able to abort the container. A stop signal
   that arrives while boot is still running is not a boot failure:
   boot stops where it is (a probe in flight is canceled, later
   services are never started) and the normal shutdown path below
   takes over, with its exit code.

## Reload

`SIGHUP` (or `zpctl update`) re-reads `/etc/zpinit/` and diffs against
the running set. Added or restart-flagged runners are registered
synchronously; their boots run in a single detached goroutine, one at
a time in filename order, so readiness still blocks the next start.
The boot goroutine uses `runnerCtx`, not the reload caller's context,
so it survives client disconnect.

Back-to-back reloads serialize their boot phases on `reloadBootMu`:
reload N+1's adds wait for reload N's adds to finish booting before
they start. Without this, two reloads landing seconds apart could
boot their adds concurrently and break the "later filename does not
start until earlier filename is ready" invariant that initial boot
relies on.

`exit_code_from` is rebound on every reload, so the watched service
can be added, removed, or retargeted. Each installation carries a
generation counter; a watcher goroutine re-checks its generation before
firing, because cancelling the old watcher does not synchronize with
its progress. See Shutdown for what the watcher fires on.

Each service file is parsed and validated independently (see
`docs/configuration.md`). A file that fails to parse or validate is
skipped, recorded in `Config.SkippedFiles`, and excluded from the
diff's remove set: a service whose file just became unparseable is
left running with its last-good config rather than being torn down
over a typo. The valid files reload normally. `zpctl` exits non-zero
when any file was skipped; daemon boot and SIGHUP log and continue.

### Live resource watcher

The watcher is **gated**: `runSupervise` starts it only when
`Config.NeedsResourceWatch()` is true, i.e. some service declares
`replicas = "auto"` or a non-empty `reload_on_change`. Those are the
only two consumers of a committed `Change`, so with neither present
the loop would poll for nobody — and with a few hundred containers on
one host that idle poll is the largest thing zpinit does. When the
watcher is off, `ZPINIT_CPU_COUNT` / `ZPINIT_CPU_QUOTA` /
`ZPINIT_MEMORY_BYTES` stay at their boot-time detected values.
`Orchestrator.SetConfigCommitHook` re-evaluates the predicate after
every committed reload so a newly-added auto / `reload_on_change`
service still arms it (`Watcher.Start` is idempotent and reports
whether it was the call that started polling). The transition is
one-way: removing the last such service leaves the watcher running.

`Start` takes the snapshot the orchestrator is acting on as its
baseline and observes once as soon as the loop runs. A watcher started
by a reload hours after boot therefore reports limits that moved in
the meantime as an ordinary change, instead of adopting them silently
while the orchestrator keeps the boot-time values.

When started, the watcher's trigger is **inotify, not polling**. It
arms `IN_MODIFY` watches on the cgroup limit files of the RESOLVED
cgroup directory (`cgroupLimitPaths`: the v2 and v1 paths together,
whichever exist) and parks on a blocking read. Every runtime-driven quota change is a
userspace write to one of those files — `docker update`, a Kubernetes
in-place pod resize, systemd — and the kernel raises `IN_MODIFY`
through the generic `vfs_write` path, so the event arrives in
milliseconds and an idle container costs zero wakeups. Only
`IN_MODIFY` is requested: `IN_ACCESS`/`IN_OPEN` would fire on the
`Detect` a wake triggers, making the loop self-sustaining.

An event carries no usable payload. The runtime writes `cpu.max` and
`memory.max` as separate, non-atomic writes, so a wake can land on a
half-applied change; the wake means only "re-`Detect`", and the
debounce below settles it. Watches are re-armed on every observation
rather than tracked — `inotify_add_watch` is idempotent, returning the
same descriptor — which self-heals an `IN_IGNORED` (the inode went away
under a cgroupfs remount, silently dropping the watch) and a transient
`ENOSPC` (another process in the container exhausting the per-UID watch
budget).

Wakes are rate-limited to one observation per `observeCooldown`
(100 ms). Because wakes are demand-driven, a process with write access
to cgroupfs (cgroup delegation: nested containers, systemd-in-container)
could otherwise drive a full `Detect` per write. A wake inside the
window is deferred to the end of it, never dropped, so batching costs
latency and never correctness.

A backstop ticker (`[resources] poll_interval`, default 15 min) re-runs
`Detect` on its own. It is not the primary path; it covers only what
inotify cannot see: a limit the kernel derives internally rather than
by a write to our file (a parent cgroup's cpuset propagating into
`cpuset.cpus.effective`), and a sandbox runtime that accepts the watch
but never delivers, which is silent and undetectable. Off Linux there
is no notifier at all and the backstop carries the whole job.

Both triggers run the same observation, and the debounce below is
unchanged from the polling design. When the exposed integer
(`ZPINIT_CPU_COUNT`) or uint64 (`ZPINIT_MEMORY_BYTES`) value differs
from the last committed Snapshot, a per-direction debounce timer starts
(`scale_down_after` when any dimension moves down, including
mixed-direction moves; `scale_up_after` only when everything moves
up). If the new value still holds when the timer fires, the
watcher commits and emits a `Change` carrying the new Snapshot and
the list of dimensions (`"cpu"`, `"memory"`) that moved. A
transient flip that returns to baseline within the debounce window
emits nothing.

The subscription channel holds one `Change` and the watcher never
blocks on it, so a commit made while the previous one is still being
applied (a scale-down waits out `stop_timeout`) can be dropped. A
receive is therefore only a wake-up: the dispatch loop
(`syncResources`) reads the watcher's current snapshot, derives the
changed dimensions by comparing it with the snapshot the orchestrator
has applied, and repeats until the two agree.

The orchestrator's `OnResourceChange` does the applying:
it updates the internal `resourceEnv` (so the next reload-driven
recompose of baseEnv sees the new values), recomposes baseEnv via
the installed builder so freshly-spawned children pick up the new
env, then fans out a reload action to every runner whose
`reload_on_change` list intersects the changed dimensions.
A service with `reloadable = false` and neither `reload_signal` nor
`reload_command` is left out of the fanout: its reload would be a
restart. Sub-integer quota wobble that doesn't move the floor is
invisible by construction.

Together the gate and the inotify trigger make an idle container's
resource tracking free: containers with no `replicas = "auto"` /
`reload_on_change` service run no watcher at all, and the ones that do
sleep in the kernel until a quota actually moves. The remaining known
cost is `Detect` itself, which re-reads `/proc/cpuinfo` in full on
every observation — cheap now that observations are rare, but the
obvious next optimization is to cache the `/proc` half (it cannot
change for a running container) and re-read only the cgroup files.

### Per-service reload action

`zpctl reload <name>` and the watcher-driven `OnResourceChange`
trigger both run through `Orchestrator.ReloadService`, which
dispatches per runner:

- `reload_signal` set → `SignalGroup`. In-place; the running process
  re-reads its config (or whatever it's wired to do on the signal).
- `reload_command` set → one-shot spawned via the centralized
  reaper. Runs with the service's `user`, `group` and `cwd`, and
  inherits its env so it sees `ZPINIT_CPU_COUNT` and friends. Capped at 30 s before we stop waiting on it. Non-zero
  exit codes are surfaced as `zpctl reload` errors with the
  "service still running" qualifier, so CI pipelines that chain
  `zpctl reload && next` fail closed on a broken reload payload
  without restarting the supervised process itself.
- Neither → full stop+start (same as `zpctl restart`).

Parallelism mirrors `stopRunnerGroup`: parallel within a replica
group, serial between filename groups. `zpctl reload` with no
arguments stays a backwards-compatible alias for `update`
(config reread + apply).

## Shutdown

Three things end a supervise-mode container: a signal, `zpctl
shutdown`, and the `exit_code_from` watcher. Nothing else does, once
boot has completed. A service crashing, crash-looping to FATAL, or
being stopped by an operator leaves PID 1 running, which is what keeps
`docker exec` and `zpctl` usable on a container whose app is broken.
(Initial boot is the exception, and it happens before this section
applies: see Boot sequence step 4.)

`exit_code_from = "<service>"` opts one service into owning the
container's lifetime. The watcher fires only when that service reaches
a terminal state *on its own*: an exit under a policy that does not
restart it, or FATAL after the crash budget runs out. Reaching Stopped
because an operator stopped it does not count, and `RestartCtx`
transits Stopped between its stop and start halves, so treating any
terminal edge as final used to make `zpctl restart <target>` shut the
container down seconds after the service had come back up. Each
terminal transition latches why it happened (`Runner.LastTerminal`,
written before the state change so an observer woken by the transition
already sees it); the watcher reads the latch, and on an operator edge
parks in `WaitLeftTerminal` and resumes watching rather than returning,
so a service restarted once can still end the container later. Firing
closes `earlyShutdownCh`, which `Run` selects on alongside `ctx.Done`,
and the container exits with the service's code (`128 + signal` if it
was signaled).

`SIGTERM`, `SIGINT`, or `SIGQUIT` to PID 1 triggers `stopAll`
(`SIGQUIT` for supervisord parity: operators use `kill -QUIT` there
for graceful shutdown). See "Signals" below for how every other
signal is kept from killing PID 1. Once shutdown begins, mutating control
verbs (`start`, `restart`, `update`, reloads, autoscale commits) are
refused and the control socket stops accepting connections, so no
service can be spawned into a teardown that would never stop it
gracefully. Services are
teardown'd by filename group, in reverse filename order. Between
groups the teardown is sequential: filename order encodes dependency
order during boot, so reverse-serial between groups lets dependents
drain through their dependencies before the dependency itself
receives `SIGTERM`. WITHIN a group (all replicas of one filename),
replicas are signaled and awaited in parallel: they are the same
logical service and have no inter-replica flush ordering, so
serializing them would multiply teardown time by N for no semantic
gain. Per-runner `SIGKILL` escalation (handleStopKillTimeout) bounds
any stuck replica.

The outer wait budget is recomputed at signal time (it can't be
snapshotted at boot, because reload can change service count and
`stop_timeout` after launch). The budget counts one `(stop_timeout +
reapGrace)` per filename group, not per runner, matching stopAll's
parallel-within-group schedule. The supervisor outer wait must always
cover stopAll's inner wait, otherwise the runtime hard-kills PID 1
mid-graceful-shutdown.

The same parallel-within-group / serial-between-groups schedule
applies to `Reload`'s remove and restart-stop paths via
`removeServiceGroup`, including the reverse filename order between
groups: deleting `10_redis.toml` and `20_php.toml` in one reload
drains php through redis before redis is signaled, exactly like
shutdown. Without the group parallelism, `replicas = 64` with the
default 10s stop_timeout would burn ~16 minutes per logical service
on stuck children during a reload.

A second `SIGTERM`/`SIGINT`/`SIGQUIT` arriving while the shutdown
wait is already running is deliberately ignored: graceful stop is
already proceeding at full speed and per-runner `SIGKILL` escalation
is the accelerator. For an immediate hard kill, use the runtime's
(`docker stop -t 0`); Pdeathsig takes the children down with PID 1.

## Signals

Two catchers are installed at startup and live for the whole process
(`cmd/zpinit/signals.go`):

- **The stop latch** catches `SIGTERM`, `SIGINT` and `SIGQUIT` and
  latches the first one. Every phase watches the same latch: the
  entrypoint.d context, the resident wrap, the supervise loop and
  rescue. A stop landing between two phases is therefore neither lost
  nor fatal. (Before the latch, a `SIGTERM` between entrypoint.d and
  the supervise loop's `Notify` killed the process outright.) Later
  stop signals are swallowed: the graceful stop is already running.
  In machine mode it also catches `SIGUSR1` and `SIGUSR2`, busybox's
  `halt` and `poweroff` requests to PID 1, which leave the sink there
  ([machine-mode.md](machine-mode.md#reboot-halt-and-poweroff-inside-the-machine)).
- **The sink** catches every other catchable signal except the ones
  whose default is to be ignored or to stop the process (`CHLD`,
  `URG`, `CONT`, `TSTP`, `TTIN`, `TTOU`, `WINCH`) and 32 to 34. Without
  a `Notify`, the Go runtime ends the process on `HUP`, and on `QUIT`,
  `ILL`, `TRAP`, `ABRT`, `BUS`, `FPE`, `SEGV`, `STKFLT` and `SYS` when
  they are sent by `kill` (a real fault still panics). For a
  container's init that is an abrupt death; for the kernel's init it is
  a kernel panic. The sink discards, or in the resident wrap forwards
  to the CMD's process group (all but `SIGPIPE`).

Both use `Notify`, never `signal.Ignore`: `SIG_IGN` survives `execve`
and would hand the wrap-mode CMD a polluted disposition table, while a
caught signal resets to its default across the exec. Container mode
installs them after the one-shot commands (`--version`, `--doctor`,
`--plan`, `--check-config`), which stay interruptible.

## Resident wrap (`--init`)

Wrap mode normally `syscall.Exec`s the CMD. With `--init` (or
`ZPINIT_INIT=1`) it forks it instead, the way tini does: the CMD runs
in its own process group (put in the terminal's foreground when stdin
is zpinit's controlling terminal, so job control and Ctrl+C behave as
if it ran directly; a tty that is not, such as `/dev/console` under
`init=zpinit`, is left alone) with
`Pdeathsig: SIGKILL`, and zpinit stays as PID 1 running the reaper
loop. A stop signal is forwarded to the group (as received in a
container; machine mode sends the image's stop signal instead), then
`SIGKILL` after `default_stop_timeout` (machine mode: the machine's
stop timeout). zpinit exits with the CMD's status, `128 + N` for a
signal. It is a flag rather than a fourth mode because exec-vs-fork is
orthogonal to whether entrypoint.d ran. Default stays exec, since
forking changes the workload's PID and signal semantics.

## Machine mode

When zpinit is the kernel's own init it runs in machine mode; see
[machine-mode.md](machine-mode.md) for the contract (detection,
`machine.json`, Ctrl+Alt+Del, teardown, the reset line, rescue, vsock
exec). In the code it is a thin layer: `internal/machine` (detection,
settings, `End`), `internal/vsockexec` (the exec listener; its wire codec is the
public `execproto` package, the one package outside `internal/`,
because host-side clients and test harnesses import it), and
`cmd/zpinit/machinemode.go`. `main` routes every way out through one
`exit` closure, which in machine mode calls `machine.End` instead of
`os.Exit`, so no path returns from PID 1.

## Reaping

One `wait4(-1, WNOHANG)` site, in `internal/reaper.Reap`, dispatched
by PID to per-service exit channels. Never `cmd.Wait()` per service:
the two race against each other; whichever the kernel satisfies first
wins, the loser gets `ECHILD`, the exit code is lost. tini does it the
same way.

`SpawnTracked` holds its mutex across `cmd.Start()` so the new PID is
registered atomically, closing the spawn-then-track race for
fast-dying children.

In machine mode the reaper also attributes `SIGKILL` deaths of
tracked children to the OOM killer (`SetOOMDetector`, backed by
`machine.KernelOOM` reading `/dev/kmsg`) and sets
`ExitInfo.OOMKilled`. The lookup runs off the reap loop, once per
`Reap` batch, so a stop deadline that SIGKILLs many children does not
reap them one kernel-log read at a time; only those children's
`ExitInfo` waits for it. See
[machine-mode.md](machine-mode.md#out-of-memory-kills).

The SIGCHLD loop (`startReapLoop`) runs in supervise mode, the
resident wrap and rescue. It starts only after entrypoint.d finishes,
because entrypoint.d still waits on its scripts with `cmd.Wait` (no
reaper exists that early); a concurrent `wait4(-1)` would steal their
exit codes. Anything that spawns through the reaper (services, the
resident wrap's CMD, vsock exec sessions) therefore starts after
entrypoint.d too.

## In-place upgrade

`zpctl upgrade [PATH]` replaces the running zpinit with another zpinit
binary by `execve`. The process is the same one before and after: same
PID, same children, same open stdout and stderr. Only the program
changes. Nothing is restarted, so a service keeps its PID, its open
connections and its uptime.

zpinit does not fetch the binary. Whoever manages the host or the
image puts it in place (written next to the old file and renamed over
it; overwriting a running binary fails) and then runs the command.
`PATH` defaults to the path zpinit was started from, which after such
a rename names the new file. Name the path explicitly when the old
binary was moved aside instead: zpinit follows a rename of its own
file and would compare itself with itself.

It is available in supervise mode in a container or on a host. Machine
mode refuses it, and the resident wrap (`--init`) has no control
socket to ask over.

### Sequence

The outgoing image (`upgrader.run` in `cmd/zpinit/upgrade_linux.go`)
works on the supervise loop, so an upgrade cannot overlap a `SIGHUP`
reload or the start of a shutdown. Every step before the last can be
undone, and is, when a later one fails:

1. **Compare the binaries** by SHA-256. Identical: answer "nothing to
   do", exit 0. That makes the command safe to run on every pass of a
   config management tool.
2. **Hold the supervisor still** (`Orchestrator.Quiesce`). No reload,
   no boot of an added service, no state-changing control verb and no
   log rotation pass may be in flight, and none can start until the
   upgrade is over.
3. **Check the configuration.** The files on disk must describe what
   is running (see below). Their text is read once and kept.
4. **Pre-flight.** The new binary is run as an ordinary child process
   with `--upgrade-check` and a state like the real one on stdin. It
   must parse it, accept the command line zpinit was started with
   (the switch execs it with that same command line), accept the
   configuration with its own loader, find a service file for every
   instance, and print a fixed answer line. Exit status 0 alone is not
   enough: `/bin/true` exits 0 too.
5. **Freeze.** The reap loop is stopped, every runner is parked
   between two events (after settling an exit it had already been
   handed), and spawning is paused. From here the set of children
   cannot change from zpinit's side. A child that dies now stays a
   zombie, which the next image reaps.
6. **Switch.** The final state goes into an anonymous in-memory file,
   and zpinit calls `execve` on the new binary with the original
   arguments.

The incoming image (`runTakeover`) recognizes the handover by an
environment variable naming the inherited descriptors, removes it at
once, and carries on from the state instead of booting: no config read
from disk, no `entrypoint.d`, no service start. Each handed-over
instance gets its runner back in the state it was in, with its child
registered for reaping before the reap loop exists. The control socket
is not bound again: the listening socket itself crossed the `execve`
and is adopted, so no file is created and a `zpctl` that connects
during the switch waits a moment instead of being refused. The waiting
`zpctl upgrade` gets its answer on the connection it opened to the old
image, which crossed the `execve` as well.

### What crosses and what does not

Carried in the state: the configuration as TOML text, the environment
zpinit was started with, what `entrypoint.d` added to it at boot, and
per instance the state, PID, start time, crash count, spawn count,
readiness, and how it last exited. The configuration travels as text
on purpose. The config file format already has to stay readable across
versions; zpinit's internal structs do not, and an old image's structs
would be the wrong thing to hand a new one.

Not carried: timers. A service waiting out a backoff waits its initial
backoff again; log rotation's interval starts over. Resource limits
are detected afresh, and `replicas = "auto"` services are rebalanced
against the new reading afterwards.

Connections the old image had already accepted end with it: a `zpctl
tail --follow` stops with a stream error and has to be started again,
and a `zpctl status` caught in the instant of the switch reports the
daemon unreachable once.

### What it refuses

An upgrade that cannot be done cleanly right now is not attempted.
`zpctl upgrade` exits 1 and the message says which case it is:

| Message | Meaning |
| --- | --- |
| `upgrade not possible right now: ...; try again` | Something is in flight: a reload, a service still booting, stopping or not started yet, a control verb, a readiness probe or reload command. Nothing is wrong; run it again. |
| `the configuration on disk is not the one that is running` | A service file or `[env]` was edited and not applied, or a running service's file no longer loads. The next image is handed the disk's text as the running configuration, so the two have to agree. Apply the edit with `zpctl update`, or revert it. A changed file of a `reloadable = false` service counts as well and has to be reverted: `update` will not apply it. |
| `did not pass the pre-flight check` | The file is not a zpinit, is one too old to take over, does not run on this machine, or rejects the running configuration. The reason it gave follows. |
| `would be killed by the upgrade` | zpinit is not PID 1, and the named services carry the parent-death signal (see [security.md](security.md#parent-death-signal-and-pdeathsig--false)). |
| `not supported in machine mode` | As it says. |

### When the new binary cannot take over

The pre-flight check runs the takeover's own parsing on the takeover's
own input, so what it lets through is a binary that reads this state.
A failure after it is a bug in the new binary, and the takeover is
built so that it still does not cost PID 1:

- The takeover first builds everything from the state without touching
  anything outside the process. If that fails, or panics, or the new
  binary does not accept the command line it was exec'd with, it
  **rolls back**: it `execve`s the previous binary, which it inherited as an
  open descriptor, with the same state. That image wrote the state and
  nothing has changed since, so it resumes where it stopped. `zpctl
  upgrade` reports the failure and exits 1. Until the next upgrade or
  restart, `ps` shows the process under the descriptor's number
  instead of `zpinit`, because that is the path it was exec'd by.
- After that, the takeover starts reaping and there is no way back.
  From there on nothing is fatal: a service that fails to start is
  logged, never a reason to exit. Should the inherited control socket
  be unusable, a new one is bound before any service can be started
  (the rule a boot follows), and if that fails too `zpctl upgrade`
  exits 1 and says that zpinit is running without one.
- If the rollback itself fails, zpinit stays alive as a bare init
  (`runDegraded`): it reaps, logs loudly that it is degraded, and
  supervises nothing. The services keep running. There is no control
  socket; on a stop signal it asks its children to terminate and
  exits. Exiting right away would have been simpler and would have
  killed every process in the container.

What none of this covers is a new binary that crashes outright in the
first instants after the `execve`, before its own code runs or in a
way it cannot catch. PID 1 then dies as it would from any other crash
of zpinit.

### Limits worth knowing

- **Both sides need the feature.** A binary without `--upgrade-check`
  fails the pre-flight check, so there is no downgrade below the first
  version that has it. The state carries a format number
  (`handover.Format`); it changes only when an older reader would
  misread the new layout, and a reader turns down a number it does
  not know.
- **The command line stays.** The new binary is started with the
  command line the old one was started with; a running container
  cannot be given another. A version that drops or renames a flag
  cannot be upgraded to in place from an instance started with that
  flag: the pre-flight check refuses, and the container has to be
  restarted with a new command line. For the same reason a flag that
  is no longer needed is better kept as one that does nothing.
- **A stop signal in the switch.** `execve` resets signal handlers,
  and the new image needs a moment to install its own. A `SIGTERM`
  that lands exactly there is lost (for PID 1 of a container the
  kernel drops a signal that has no handler), and the runtime's stop
  timeout then ends the container the hard way. The window is a few
  milliseconds; the old image checks for a pending stop immediately
  before the `execve`, and the new one installs the stop latch as its
  first act.
- **Processes that asked for their own parent-death signal.** zpinit
  as PID 1 sets none on its services, but a process can ask the kernel
  for one itself (`prctl(PR_SET_PDEATHSIG)`, `setpriv --pdeathsig`).
  `execve` ends every thread of zpinit but one, and the kernel counts
  that as the parent dying for children of the others. Such a process
  receives its signal during an upgrade.
- **The image.** The binary on disk lives in the container's writable
  layer. A container recreated from its image starts whatever zpinit
  the image has.

## Control protocol

`zpctl` talks to zpinit over a Unix socket (default
`/run/zpinit.sock`) with a line-based plaintext format. Each request
is one line, each response is a status line plus zero or more body
lines, terminated by `.` on its own line. Operators can debug live
with `nc` or `socat`.

State names match supervisorctl exactly (`RUNNING`, `STOPPED`,
`BACKOFF`, `FATAL`, ...) so existing muscle memory transfers.

Target syntax transfers too. The daemon resolves every verb's service
argument through `resolveTarget`, which only understands the native
forms `NAME` (all replicas) and `NAME/N` (one replica). supervisord's
`group:process` targets are translated to those forms **client-side in
`zpctl`** (`translateSupervisorTarget`), before the request leaves the
client: `NAME:*` and `NAME:NAME` map to all replicas, `NAME:NAME_N` (the
default `%(program_name)s_%(process_num)0Nd` naming) maps to `NAME/N`.
Service names are constrained to `[a-zA-Z0-9_-]+`, so a `:` is always
supervisord syntax and never collides with a real name; an unrecognized
process suffix is rejected client-side rather than silently widening to
the whole group. Keeping the shim in the client (not the daemon) means
it works against any daemon version: a container still running an
older `zpinit` honors `worker:*` from an updated `zpctl`.

The response status-line `code` maps 1:1 to `zpctl`'s process exit
status, and the taxonomy is stable for machine consumers: `0` success,
`1` operation failed, `2` daemon unreachable (set by `zpctl` itself on
a connect or mid-request IO error; the daemon never returns it), `3`
unknown service. The daemon wraps "no such service" resolution errors
so handlers map them to `3` (`errRespFor`); a consumer treats that as
"stopped/absent" rather than a hard failure.

Machine-readable output rides the same line protocol: `status --json`
emits one compact JSON object per body line (NDJSON), never
pretty-printed multi-line JSON, because every body line is run through
`sanitizeLine`. `resolve` returns a single JSON line the same way.

`stop`, `restart`, `update` and `reload` are non-streaming but wait for
the affected services to stop, up to one `stop_timeout` plus grace per
filename group, and `start --wait` / `restart --wait` run for a
service's `boot_timeout` plus its `[ready].timeout` on top. The
handler's dispatch budget covers that, and the client skips its fixed
30s deadline for exactly these verbs (as it does for streaming ones):
the daemon bounds the handler and always answers, so a client deadline
shorter than the daemon's budget only produced a false exit 2 while
the operation completed. `upgrade` is in the same group: its answer
comes from whichever zpinit is in charge once the switch is over, and
if none is, the connection closes with it. Every other verb keeps the
30s deadline;
that includes `stop --no-wait` and `shutdown`, which are answered as
soon as the request is queued and do not wait for the service to end.
`stop` signals all of its targets before it waits for any of them, so
`stop all` takes as long as the slowest service; a target still alive
after its `stop_timeout` plus grace makes the answer code `1`.
`update NAME...` applies only the named services' add/remove/restart
from the full diff and never commits a global `[env]` change (that
would restart every reloadable service); a later argument-less
`update` still applies the deferred global change. It shares Reload's
apply path (`applyReloadDiff`); only the diff is filtered and the
committed config keeps the running globals.

A small protocol extension supports **streaming** responses for
`tail --follow`: the server writes the status line and terminator
the same way, but emits body lines as new bytes arrive on the
watched log file and only writes the terminator when the stream
ends (client disconnect, supervisor shutdown). The connection's
read deadline is cleared for the streaming verb's lifetime; the
write deadline is refreshed per drain so a wedged client is still
bounded. `zpctl` detects `--follow` (or `-f`) and switches its
client-side read loop to read body lines as they arrive rather
than buffering until the terminator. The handler opens the log file
before it writes the status line, so a file that is missing or not a
regular file fails the request with a non-zero status (and so a
non-zero `zpctl` exit) instead of a "0 ok" followed by an error in
the body.

Body lines are complete log lines: a writer caught mid-line is held
until its newline arrives instead of being delivered as two frames.
A single line longer than 32KiB is split into chunks below the
64KiB wire cap rather than aborting the client with a protocol
error. The follow loop detects rotation by inode change (logrotate's
default rename mode) and copytruncate rotation by the file shrinking
below the consumed offset; either way it keeps following the path
rather than the dead offset.

### Access control

Two layered gates:

1. **Filesystem.** Umask is set to `0o177` across the bind so the
   socket is born `0600`. Without the umask flip, `bind(2)` creates
   the socket as `0777 & ~umask` (typically `0755`), and a chmod
   afterwards comes too late: a non-root local process can
   `connect()` in between and keep the FD. There is deliberately no
   chmod at all, because `chmod(2)` follows symlinks and the path
   could be swapped in a directory another UID can write to. Umask is
   process-global, so the bind runs synchronously before the
   orchestrator starts: a service spawned inside the flip would get an
   owner-only log directory or log file.
2. **Peer credentials.** Every accepted connection is gated by
   `SO_PEERCRED`: peer UID must equal the daemon's effective UID.
   Connections from any other UID are rejected without dispatch and
   logged with peer PID. Linux-only; the macOS dev build skips this
   check.

Net effect in a typical container (PID 1 = root): only root can use
zpctl. A future move to allow non-root operators would lift the
`SO_PEERCRED` check rather than loosen the filesystem permissions.

Response framing escapes CR/LF and lone `.` body lines via
`ctlproto.sanitizeLine`, so a tainted log line surfaced by
`zpctl tail` (or a multi-line TOML parse error from `zpctl update`)
can't end the body early or split a single field across lines.

## Replicas: no cluster harness

`replicas = N` on a service produces N first-class supervised Runners
from one TOML file. The orchestrator's diff/reload layer keeps
filename as the identity key (one TOML file = one logical service),
but the in-memory runner set is the expansion: every replica has its
own PID, log file, crash budget, and zpctl row.

We deliberately did **not** ship a Node-side cluster harness (a daemon
that forks N workers behind one listening socket). Modern Node (>=
22.12.0), Bun (any 1.x), and Deno (any modern) expose `reusePort: true`
on `listen()` natively; the kernel maintains a single `(addr, port)`
group with N sockets and dispatches incoming SYNs by 4-tuple hash. No
master process, no IPC, no shared listener. Each replica is
independent. zpinit just spawns N copies; the runtime handles port
sharing.

This dropped a lot of complexity (no master goroutine, no FD passing,
no per-runtime cluster shim) at the cost of `cluster.worker.id` /
`process.send` IPC, which apps that hard-depend on Node's `cluster`
module would need to refactor away from. For the workloads zpinit
targets (PHP-CLI consumers, Sidekiq-style workers, plain HTTP servers
with no cross-worker IPC) the trade is one-sided.

`zpinit --doctor` covers the listener-floor case: it detects when any
service declares `replicas > 1` while the node binary on PATH is below
22.12.0 and emits a WARN naming the EADDRINUSE failure mode.

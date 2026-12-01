# Configuration

zpinit reads everything under `/etc/zpinit/`. Validate with
`zpinit --check-config /etc/zpinit/` before deploying, and preview the
fully-resolved boot plan with `zpinit --plan /etc/zpinit/` (loads
config, detects resources, expands replicas, prints what would have
run — no exec, no spawn).

## Layout

```
/etc/zpinit/
├── zpinit.toml         # global defaults; entire file is optional
├── services/
│   ├── 10_redis.toml   # one TOML file per service
│   ├── 20_php-fpm.toml
│   └── 99_worker.toml
└── entrypoint.d/
    ├── 10-fix-perms.sh # executable scripts run before any service
    └── 20-warmup.sh    # non-executable files are skipped (with a warning at --check-config)
```

**Filename order is load-bearing.** Services start in lexicographic
order of their filename. The numeric prefix (`10_`, `30-`) is stripped
from the resolved service name (`10_redis.toml` becomes service
`redis`); set `name = "..."` in the TOML to override.

Service names must match `^[a-zA-Z0-9_-]+$` and must be unique after
stripping prefixes. `--check-config` reports collisions.

**Hidden and disabled files are skipped.** Service files starting
with `.` (editor swap/autosave) and files ending in `.disabled` are
ignored by the loader, mirroring `entrypoint.d/`'s convention. To
take a service out of rotation without deleting the file, rename:

```
mv services/20_worker.toml services/20_worker.toml.disabled
zpctl reread        # confirms it would disappear from the running set
zpctl update        # applies (or send SIGHUP)
```

`zpctl reread` doesn't complain about either form, so dev-loop edits
under `services/` are safe.

**A malformed file is skipped, not fatal.** Each service file is
parsed and validated independently. One file that fails to parse
(e.g. a stray `replicas = ""`) or fails validation (bad `restart`,
unknown key, reserved env var) is skipped with its exact error; every
other valid file still loads. A single bad file can no longer block
the whole directory.

How a skip surfaces depends on the path:

- **Daemon boot / SIGHUP reload:** the skipped file is logged at
  `error` level and the supervisor boots (or keeps running) with the
  valid services. A typo in one service file never crashes PID 1.
- **`zpctl update` / `update NAME` / `reread`:** the valid files are
  applied, each skipped file is listed in the response with its
  error, and `zpctl` exits **non-zero** so a Puppet/CI run notices.
  A parse error in an unrelated file does not block updating a named
  service.
- **`--check-config`, `plan`, `doctor`:** report each skipped file and
  exit non-zero (a `Fail` row for `doctor`).

On `zpctl update`, a service whose file has *become* unparseable is
left running with its last-good config rather than being torn down: a
parse error is treated as "no opinion" until the file is fixed. Genuine
whole-config errors stay fatal and abort the load: a missing config dir,
an invalid `zpinit.toml`, a name collision, or `exit_code_from`
pointing at a service that didn't load.

`zpctl resolve NAME` reports the source file a name resolves to and
whether it is currently enabled, scanning `services/` fresh so it sees
`.disabled` files too (the running config only knows enabled
services). A provisioning tool uses it to locate a service's TOML
without reimplementing the prefix-stripping / `name=` override / skip
rules above.

`zpctl cat NAME...` prints the file a name resolves to, each one under
a `# PATH` header line (with ` (disabled)` appended for a parked file).
It reads `services/` fresh as well, so it works for disabled services
and for a file that was skipped over a parse error. The output is the
file as it is on disk now; after an edit that has not been applied with
`zpctl update`, the running service still uses the old content, and
`zpctl reread` lists the pending change. A name that resolves to more
than one file (a live `foo.toml` beside a stale `foo.toml.disabled`)
prints every match. `cat` takes service names only: replicas share one
file, so `NAME/N` is rejected.

## `zpinit.toml` (globals)

Every key is optional. Defaults shown.

```toml
# Behaviour when an entrypoint.d/ script exits non-zero.
# "fail" aborts the container; "continue" runs the next script anyway.
entrypoint_on_failure = "fail"

# Per-script timeout for entrypoint.d/. Slow `composer install` runs
# burn this budget, not boot_timeout.
entrypoint_script_timeout = "5m"

# Per-service time budget for start + readiness probe. Each service
# (and each replica) gets its own fresh window, both at initial boot
# and when a reload boots added or restarted services, so a slow early
# service cannot starve later services of their probe window. Size it
# for the slowest single service, not the sum. entrypoint.d scripts
# are covered separately by entrypoint_script_timeout.
#
# A service that doesn't make it inside its window has failed to boot,
# which aborts zpinit with exit 1 unless that service sets
# on_boot_failure = "continue".
boot_timeout = "60s"

# Default signal sent to services on graceful stop.
default_stop_signal = "TERM"

# Default time a service has to exit after its stop signal before
# SIGKILL escalation.
default_stop_timeout = "10s"

# Foreground-worker pattern. "default" (the default) means no service
# controls the container's lifetime: once boot has completed, zpinit
# runs until it is signaled or `zpctl shutdown` is called, whatever the
# services do (crash, go FATAL, get stopped). The one exception is
# BOOT: a service that fails its initial boot aborts zpinit unless it
# sets on_boot_failure = "continue" (see services/*.toml below).
#
# Set this to a service name and zpinit exits with that service's exit
# code once that service ends ON ITS OWN: a clean or failing exit under
# `restart = "never"`, or crash-looping to FATAL under a restarting
# policy. Both `restart` policies are supported; pick "never" for a
# one-off task, or a restarting policy when you want transient crashes
# retried but permanent failure to exit the container.
#
# Operator actions never count as the service ending. `zpctl restart`
# and `zpctl stop` on the named service leave zpinit running, so
# bouncing it does not take the container down; use `zpctl shutdown`
# for that.
exit_code_from = "default"

# Path of the zpctl Unix socket. Must be absolute, in a directory only
# the daemon's user can write to. The socket is created 0600
# (umask-tightened across bind so the file is never briefly
# world-accessible). Connecting peers are then gated
# by SO_PEERCRED: only processes running as the daemon's UID can talk
# to it. In a normal container that means root only; non-root services
# (php-fpm workers, etc.) cannot use zpctl.
control_socket = "/run/zpinit.sock"

# Fleet-wide default env. Visible to entrypoint.d scripts and to the
# wrap-mode CMD or supervised services. Not visible to `docker exec`.
# See "Globals env" below for precedence and reload semantics.
[env]
APP_ENV   = "production"
LOG_LEVEL = "info"

# Log destination and rotation defaults for services. See "Service
# logs" below.
[log]
# dir       = "/var/log/zpinit"  # unset: services log to the container's stdout/stderr
# stderr    = "stdout"           # unset: stderr gets its own destination
max_size    = "50MiB"            # rotate a log file above this size; 0 = no size limit
max_age     = 0                  # also rotate this long after the last rotation, e.g. "24h"; 0 = off
backups     = 10                 # rotated copies kept per file; 0 = truncate only
compress    = false              # gzip rotated copies (<path>.1.gz)
```

`control_socket` sets where the daemon binds. A supervising zpinit
also holds a lock on `<control_socket>.lock` so that a second
supervisor on the same socket refuses to start. On the client side,
`zpctl` resolves the socket from `--socket PATH`, then the
`ZPINIT_SOCKET` environment variable, then the `/run/zpinit.sock`
default. Point a config-management tool that shells out to `zpctl` at a
non-default socket by exporting `ZPINIT_SOCKET` once rather than
threading `--socket` through every call. (This is a public client-side
override, unlike the internal `ZPINIT_ENV_FILE` test hook.)

### Service logs

By default a service writes to the container's stdout/stderr
(`inherit`). Two things change that:

- **`[log] dir` in `zpinit.toml`** gives every service a log file
  without touching the service files: `<dir>/<name>.log` for stdout
  and `<dir>/<name>.err.log` for stderr. `/var/log/zpinit` is the
  conventional choice. A service's output then goes to its file
  *instead of* the container's stdout, never to both.
- **A service's own `[log]` table** always wins, per stream. A path
  there replaces the default file, and an explicit `"inherit"` keeps
  that stream on the container's stdout/stderr even when `dir` is set.

`stderr = "stdout"` makes stderr follow stdout to wherever that goes
(the same file, or the container's stdout), with both streams
interleaved in the order they were written. Set it on one service, or
in `zpinit.toml` to make it the default for every service that does
not name a stderr destination.

**Rotation.** Every log *file* is rotated once it grows past
`max_size`, or once `max_age` has passed since its last rotation,
whichever comes first: the content is copied to `<path>.1` (older
copies shift to `.2` ... up to `backups`, the oldest is deleted) and
the file is truncated in place. The four keys in `zpinit.toml` are the
defaults; a service's `[log]` table can override each of them.

- `max_size = 0` and `max_age = 0` switch that trigger off. With both
  off the file is never rotated (use that when logrotate owns it).
- `max_age` is an interval, not a calendar schedule: `"24h"` rotates
  a day after the previous rotation, not at midnight. Durations use
  Go syntax, so a week is `"168h"`. An empty file is not rotated.
  Together with `backups` it bounds how far back the logs reach:
  `max_age = "24h"` with `backups = 14` keeps about two weeks.
- `backups = 0` truncates without keeping a copy.
- `compress = true` gzips each rotated copy to `<path>.N.gz`. It
  happens after the live file has been truncated, so it does not
  widen the loss window described below.

What to know about it:

- The file keeps its inode and the service keeps writing through the
  descriptor it already has; no signal or restart is involved, and it
  works with any program. This is the same technique as logrotate's
  `copytruncate`, with the same cost: lines written in the instant
  between the copy and the truncate are lost.
- Limits are checked every 30 seconds, so a file can exceed `max_size`
  by whatever the service writes in that time. Disk use per file is
  bounded by roughly `max_size * (backups + 1)`, less with `compress`.
- With no backup to date the file by (the first rotation, or
  `backups = 0`), the `max_age` clock starts when zpinit first sees
  the file, so it starts over if the container restarts.
- If the copy cannot be written (full disk), the file is truncated
  anyway and the failure is logged. The limit exists to bound disk
  use; a log that cannot be rotated on a full disk only fills it faster.
- Output on `inherit` is never rotated; that is the container
  runtime's job.
- Changing a destination or a limit is a config change like any other:
  the affected services restart on the next `zpctl update`.

Existing tooling that expects other file names (a previous
supervisor's log directory, a log shipper's glob) can be pointed at
the files with symlinks *to* them. The reverse does not work: zpinit
refuses to write through a symlink at the log path itself.

### Globals env

The `[env]` block declares fleet-wide defaults that travel via
syscall.Exec / spawn (so they reach the workload but not `docker exec`).
Keys must match `^[A-Za-z_][A-Za-z0-9_]*$`; `--check-config` validates.

**Precedence chain (lowest first):**

1. `[env]` in `zpinit.toml`. Build-time defaults baked into the image.
2. Container env: Dockerfile `ENV`, `docker run -e`, `--env-file`. An
   operator can override a baked-in default at deploy time.
3. `entrypoint.d/` writes to `/run/zpinit/env`. Boot-time runtime
   discoveries (e.g. vault fetches) override both layers above.
4. Per-service `[env]` (mode 3 only). Per-service overrides win
   everything.

**This is for defaults, not secrets.** Anything in `zpinit.toml` is
baked into the image. Use `docker run -e` from your orchestrator's
secret store, or fetch in an entrypoint script and write to
`/run/zpinit/env`.

**Reload semantics (mode 3 only).** A SIGHUP / `zpctl update` that
changes `[env]` causes every reloadable service to be restarted so the
new env reaches the next spawn. Long-running children can't be given
new env retroactively; restart is the only mechanism. Services with
`reloadable = false` keep their old env and log a warning.

**`--skip-entrypoint`** (or `ZPINIT_SKIP_ENTRYPOINT=1` in the
container env, for when the entrypoint cannot be changed) still
applies `[env]`. Skipping scripts only suppresses the `entrypoint.d/`
phase; the toml layer is always evaluated.

### Resources

Optional `[resources]` block in `zpinit.toml`. zpinit detects the
container's CPU and memory budget at boot and injects three env
variables into every child (the wrapped CMD or every supervised
service):

- `ZPINIT_CPU_COUNT` — integer floor of available CPUs, minimum 1.
- `ZPINIT_CPU_QUOTA` — fractional CPU budget, e.g. `1.5`.
- `ZPINIT_MEMORY_BYTES` — memory budget in bytes, `0` for unlimited
  or undetected.

zpinit first locates **this container's own cgroup** by combining
`/proc/self/cgroup` with `/proc/self/mountinfo`, rather than assuming
the cgroupfs mount root is it. The mount root is only the container's
cgroup under `--cgroupns=private` (Docker's default on cgroup v2);
under `--cgroupns=host` (the default on cgroup v1 hosts), with the
host's `/sys/fs/cgroup` bind-mounted in, or under some Kubernetes/CRI
and LXC layouts it is the *host's* root cgroup, which carries no
limits at all. Reading it there makes a 2-CPU container look like the
whole machine.

If that resolution fails, zpinit logs a warning at boot and
`zpinit --doctor` reports it (FAIL when a `replicas = "auto"` service
is present, WARN otherwise). Treat the figures as unverified in that
case — not as "no limit".

Detection then takes the min of every source it can read: cgroup v2
(`cpu.max`, `memory.max`), cgroup v1 (`cpu.cfs_quota_us` /
`cpu.cfs_period_us`, `memory.limit_in_bytes`), the cpuset
(`cpuset.cpus.effective`; covers `--cpuset-cpus` without `--cpus`,
which sets no CFS quota), and `/proc/cpuinfo` / `/proc/meminfo`. A
container inside a VM is covered: cgroup limits and the VM's kernel
view both apply, whichever is smaller wins. On bare metal or a
microVM without cgroups, `/proc` is authoritative.

Apps decide whether to read the vars. nginx wrappers can map
`ZPINIT_CPU_COUNT` onto `worker_processes`; the JVM onto `-Xmx`; a
Node clustering shim onto `cluster.fork()` count. zpinit only
exposes the numbers.

Operator `[env]` tables (globals or per-service) may not set these
keys; `--check-config` rejects the override.

```toml
[resources]
# Subtracted from the detected budget before children see the env
# vars. Useful when a master process, sidecar, or zpinit itself
# needs headroom that workers should not assume is theirs.
reserve_cpu     = 0.5
reserve_memory  = "256MiB"

# Per-direction debounce for the live resource watcher. A change
# must hold for the configured duration before zpinit commits it
# (and reload_on_change services are reloaded). Eager scale-up,
# patient scale-down — operators rarely want a transient memory
# dip to restart their workers.
scale_up_after   = "5s"
scale_down_after = "30s"

# Backstop re-detect interval. zpinit watches the cgroup limit files
# with inotify, so a `docker update --cpus` or a Kubernetes in-place
# resize is picked up in milliseconds and this timer normally never
# does anything. Shorten it only on a runtime whose cgroupfs accepts
# an inotify watch but never delivers events (some sandbox kernels),
# where it becomes the only trigger. Longer is cheaper: a host running
# hundreds of containers pays one wakeup per container per interval.
poll_interval    = "15m"
```

`reserve_memory` must stay below the container's memory limit. If it
is as large as the limit or larger (one `zpinit.toml` for a whole
fleet, landing in a small sidecar), zpinit does not apply it: services
see the full detected limit and the boot log carries a warning.
Subtracting would leave `0`, which `ZPINIT_MEMORY_BYTES` defines as
"unlimited".

Byte sizes accept `K`/`KB`/`Ki`/`KiB` (and `M`, `G`) suffixes:
unsuffixed digits and `B`/`KB`/`MB`/`GB` use 1000-base; `Ki`/`Mi`/`Gi`
and the `iB` forms use 1024-base. `reserve_cpu` is a non-negative
float; `reserve_memory` is a non-negative byte count.

The watcher is woken by inotify on the cgroup limit files (with
`poll_interval` as a backstop) and emits a change only when the
*exposed* integer / uint64 values move and stay moved past the
configured debounce. Sub-integer quota wobble that
doesn't change `ZPINIT_CPU_COUNT` is invisible. Use
`reload_on_change` on a service to subscribe to either dimension.

**The watcher only runs when something consumes it.** zpinit starts
it if any service declares `replicas = "auto"` or a non-empty
`reload_on_change`, and skips it entirely otherwise — a poll loop in
every container costs a wakeup per second on the shared host to track
a quota that changes about never. With the watcher off, the three env
vars keep their boot-time detected values for the container's life;
a service that wants them refreshed on its next respawn opts in with
`reload_on_change`. A reload that adds the first such service starts
the watcher; removing the last one does not stop it again (it keeps
running until the container restarts). Boot logs which way it went.
A watcher started that way begins from the boot-time values: if the
limits changed while it was off, it reports that within the debounce
window like any other change.

The `[resources]` values themselves (reserves and debounce windows)
are read once at boot; a `zpctl update` after editing them has no
effect until the container restarts.

## `services/*.toml` (one per service)

```toml
# Required. argv passed to the service. No shell, no env interpolation.
command = ["redis-server", "--daemonize", "no"]

# Optional override. Default is the filename with numeric prefix and
# .toml extension stripped.
name = "redis"

# Working directory.
cwd = "/var/lib/redis"

# Drop privileges. Names or numeric IDs, resolved as container
# runtimes do: the user's supplementary groups come from /etc/group,
# and a numeric uid with no passwd entry runs with gid 0 (or `group`).
# Neither set: the service runs as zpinit does.
user  = "redis"
group = "redis"

# Restart policy: "always" (default), "on-failure", or "never".
restart = "always"

# Crash backoff. Doubles from initial to max; resets after the service
# stays up for backoff_reset_after; gives up after
# max_consecutive_crashes consecutive crashes (FATAL state).
backoff_initial     = "1s"
backoff_max         = "30s"
backoff_reset_after = "60s"

# Retry budget before FATAL. Default 5. 0 means never give up, the
# equivalent of Docker's `--restart always`: the service backs off at
# backoff_max forever instead of going FATAL.
max_consecutive_crashes = 5

# What this service failing its INITIAL boot does to the container.
# "fail" (default) aborts PID 1 with exit 1, so an orchestrator sees a
# container that could not start rather than one idling while it looks
# healthy. "continue" logs the failure and carries on supervising: the
# service is left in whatever state it reached (BACKOFF or FATAL under a
# restarting policy, STOPPED otherwise), stays visible in `zpctl
# status`, and the services behind it still boot.
#
# Set "continue" when operators need to get INTO a broken container to
# repair it: a dev image where `docker exec` and `zpctl restart <svc>`
# are the recovery path is the main case. Only initial boot consults
# this; a service added by a reload has never been able to abort the
# container.
on_boot_failure = "fail"

# Graceful stop. Falls back to globals if unset. Any standard signal
# name, with or without the SIG prefix. On container stop the service
# files are stopped one after another, so the runtime's grace period
# has to cover their sum: see "Shutdown time and the runtime's grace
# period" below.
stop_signal  = "TERM"   # or "INT", "QUIT", "USR1", "HUP", "PWR", ...
stop_timeout = "10s"

# Only matters when zpinit is NOT PID 1 (run by another init, on a
# host). Default true: the service gets SIGKILL from the kernel if
# zpinit itself dies, so nothing outlives its supervisor. Set false for
# a process that must survive zpinit being replaced; `zpctl upgrade`
# refuses to upgrade over a service that has it on. As PID 1 zpinit
# never sets the signal and this key has no effect: the kernel ends
# every process with PID 1 anyway. See docs/security.md.
pdeathsig = true

# Default true. Set false if the service should be left alone across
# config reloads (a long-running batch job, for example). zpinit then
# never restarts it on its own: not for a changed service file, not
# for a changed [env], and not for a resource change it subscribes to
# through reload_on_change (including the implicit subscription of
# replicas = "auto"). A reload_signal / reload_command still runs on a
# resource change, because that reloads in place. `zpctl restart` and
# `zpctl reload NAME` are operator actions and always work.
reloadable = true

# Number of independent supervised copies of `command`. Accepts an
# integer (default 1) or the string "auto", which lets zpinit track
# the detected CPU count for you. Each replica is a first-class
# child with its own PID, log file, and crash budget;
# ZPINIT_REPLICA_INDEX=0..N-1 is injected into each replica's env
# (when replicas > 1, or whenever replicas = "auto").
#
# replicas = "auto" implies reload_on_change = ["cpu", "memory"]
# unless the operator sets it explicitly (use reload_on_change = []
# to opt out). The scaler picks the new target after each
# committed resource change and adds or removes replicas to match.
# replicas_min / replicas_max bound the auto count (both optional):
#   - replicas_min raises the floor above the natural CPU count;
#     useful for I/O-bound queue workers ("16 sidekiqs even on a
#     2-CPU box").
#   - replicas_max caps the count from above.
# Setting either alongside a static (integer) replicas value is a
# validation error. min defaults to 1, max to unbounded (subject to
# the 64 typo guard).
#
# Replicas of an app that binds a port without SO_REUSEPORT support
# will collide with EADDRINUSE on all but the first; `zpinit
# --doctor` catches the common cases. See clustering.md for the
# listener case and the PM2 comparison.
replicas = 1
# replicas = "auto"
# replicas_min = 1
# replicas_max = 8

# In-place reload action for `zpctl reload <name>`. At most one of the
# two may be set; both unset means `zpctl reload` falls back to a full
# stop+start cycle (so operators can always say "reload" and have it
# do the right thing per service).
#
#   reload_signal  — send a signal to the service's process group. The
#                    process keeps running; whatever it does on the
#                    signal is its own concern (nginx re-reads its
#                    config on HUP, php-fpm reloads on USR2, …).
#   reload_command — exec a one-shot command that talks to the live
#                    process via its own IPC (`nginx -s reload` over
#                    the daemon's Unix socket, for example). Runs as
#                    the service does: its env, `user`, `group` and
#                    `cwd`. stdout/stderr go to zpinit's log. Non-zero
#                    exit is logged but does not kill the service.
#
reload_signal  = "HUP"
# reload_command = ["/usr/sbin/nginx", "-s", "reload"]

# When set, the live resource watcher automatically reloads this
# service whenever the listed dimension's exposed value moves
# (after the configured scale_up_after / scale_down_after
# debounce). The action is whatever reload_signal / reload_command
# declares, falling back to full restart (skipped, with a log line,
# for a service with reloadable = false). Unset means the operator
# must run `zpctl reload` manually to apply changes; an explicit
# empty list (`reload_on_change = []`) opts out (relevant when
# replicas = "auto", which otherwise defaults to ["cpu","memory"]).
# Allowed values: "cpu", "memory".
reload_on_change = ["cpu", "memory"]

# Per-service environment variables. Merged on top of inherited env.
[env]
LOG_LEVEL = "info"
DATABASE_URL = "postgres://..."

# stdout/stderr destination. "inherit" (default) writes to the
# container's stdout/stderr (the right answer for almost everything).
# Left unset, a stream takes the [log] default from zpinit.toml: a
# file under `dir` when that is set, else "inherit".
# A path writes to a file with O_APPEND|O_NOFOLLOW: a symlink at the
# leaf of the path is rejected at spawn time. Symlinked parent
# directories resolve normally.
#
# For replicas > 1, log paths default to a shared file: every replica
# writes to the same path. Linux O_APPEND is atomic for line-sized
# writes (<= PIPE_BUF, typically 4096 bytes), so concurrent appends
# from N replicas don't tear at line boundaries for normal log output.
#
# To get per-replica files instead, put `{index}` in the path; it
# expands to 0..N-1:
#   "/var/log/consumer-{index}.log" -> "/var/log/consumer-0.log", ...
# "inherit" is unchanged across replicas.
[log]
stdout = "inherit"
stderr = "inherit"   # or "stdout": follow stdout's destination
# Rotation of file destinations; both default to zpinit.toml's [log].
# max_size = "50MiB"   # 0 = no size limit for this service's files
# max_age  = "24h"     # 0 = no age limit
# backups  = 10        # 0 = truncate without keeping a copy
# compress = true      # gzip rotated copies

# Optional readiness probe. Until this exits 0, the next service in
# filename order does not start. Runs as the service does: its env,
# `user`, `group` and `cwd`.
[ready]
command  = ["redis-cli", "ping"]
interval = "500ms"   # delay between probe attempts
timeout  = "30s"     # give up after this long
on_timeout = "fail"  # "fail" aborts boot; "continue" proceeds anyway
```

`[ready].on_timeout` and `on_boot_failure` answer two different
questions and both apply, in this order: `on_timeout` decides whether a
probe that never passes counts as a boot failure at all, and
`on_boot_failure` decides what a boot failure does to the container. So
`on_timeout = "fail"` plus `on_boot_failure = "continue"` means "a
service that never becomes ready has failed, log it and keep the
container up", which is a legitimate combination and not a
contradiction. `on_timeout = "continue"` makes the probe advisory, and
then `on_boot_failure` never comes up for the probe (the service can
still fail boot by dying before it is ready).

## Shutdown time and the runtime's grace period

On a stop signal zpinit stops the service files **one after another**,
in reverse filename order, so that a service drains while the ones it
depends on are still up. Each file gets its own `stop_timeout` before
SIGKILL; the replicas of one file are stopped together.

The container runtime has its own deadline, and it does not know about
any of this: `docker stop` waits 10 seconds by default
(`-t` / `stop_grace_period` in Compose), Kubernetes 30
(`terminationGracePeriodSeconds`). When it expires the runtime
SIGKILLs zpinit, and every service that was still draining or had not
been signalled yet dies with it, uncleanly.

So set the runtime's grace period to at least the time your services
need **in sum**, not the longest one. With `10_redis`, `20_php-fpm` and
`30_nginx`, where nginx drains for 8s and php-fpm for 5s, a 10s grace
kills php-fpm mid-drain and redis without a signal; the grace period
has to be 13s plus what redis itself needs. `zpinit --plan` prints the
upper bound (every service using its full `stop_timeout`, plus 5s each
to reap); the real figure is usually far lower.

supervisord and PM2 signal all their processes at once, so an image
migrated from either can need a longer grace period than it had.

## `entrypoint.d/`

Plain executables (any language with a shebang). zpinit runs them in
filename order, each with `entrypoint_script_timeout` applied. A
non-zero exit is fatal unless `entrypoint_on_failure = "continue"`.
A script that exceeds its timeout counts as failed even if it exits 0
after receiving SIGTERM. A stop signal (`docker stop`) during the
entrypoint phase aborts the remaining scripts; `entrypoint_on_failure
= "continue"` does not override a stop request.

Files matching `.*` (dotfiles) or ending in `.disabled` are skipped
silently. Non-executable files are skipped with a warning at
`--check-config`.

Scripts can write key=value lines to `/run/zpinit/env` to export env
vars to all services, and to a wrapped CMD. A `PATH` exported here
also affects how the CMD binary is resolved in wrap mode, matching
what the exec'd process will see. A line may be up to 1 MiB long; a
longer one fails the boot.

zpinit removes the file before the first script on every start. A
restarted container keeps its filesystem, and without that the values
from the previous start would be read back in: a script has to write
what it wants set each time it runs, and a file baked into the image
is discarded too (put static defaults in `[env]`). The exception is
machine mode, where the file is handed over for each boot and kept. (Test-only: `ZPINIT_ENV_FILE` overrides
the path.)

## Validation

```sh
zpinit --check-config /etc/zpinit/
```

Loads everything, applies defaults, validates, and either prints a
one-line OK summary or every error found in one pass. Exit 0 / 1. A
service file that fails to parse or validate is reported as `skipped`
(with its error) and forces exit 1, but the remaining valid files are
still checked. Whole-config errors (invalid `zpinit.toml`, name
collisions, `exit_code_from` to a missing service) abort the load.

An unknown key in `zpinit.toml` is a warning, not an error: it is
named, ignored, and the rest of the file applies. This file decides
whether PID 1 starts at all, so a typo or a key meant for a newer
zpinit must not keep the container down. The warning appears at boot,
on reload, and in `--check-config` (which still exits 0). TOML syntax
errors and invalid values in `zpinit.toml` remain fatal, and unknown
keys in a service file still skip that file.

`--check-config` validates:

- TOML syntax and unknown keys (typos surface here; a warning for
  `zpinit.toml`, a skipped file for a service).
- Service name uniqueness after prefix stripping.
- Service name pattern (`^[a-zA-Z0-9_-]+$`).
- `command` is non-empty.
- `restart`, `on_boot_failure`, `entrypoint_on_failure`,
  `[ready].on_timeout` are valid.
- `default_stop_signal` and per-service `stop_signal` are recognised.
- `exit_code_from` references an existing service (or is `"default"`).
  Pointing it at a service with `replicas > 1` or `replicas = "auto"`
  is rejected (ambiguous: which replica's exit code would win?).
  This check is deliberately fatal even when the target's own file is
  merely skipped for a parse error: booting without the service whose
  exit decides the container's fate would supervise a workload that
  can never exit correctly, so the error names the skipped file(s)
  and the whole config is refused until it is fixed.
- `replicas` is in `[1, 64]`; the same 64 cap bounds auto targets,
  `replicas_min`, and `replicas_max`.
- All durations (`boot_timeout`, `stop_timeout`, backoff settings,
  `[ready]` interval/timeout, entrypoint script timeout) are
  non-negative.
- `[log]` destinations are `inherit`, an absolute path, or (stderr
  only) `stdout`; `[log].dir` is absolute; `backups` is in `[0, 1000]`;
  `max_age` is non-negative.
- Byte sizes (`reserve_memory`, `[log].max_size`) parse, use a known unit, and fit in
  64 bits.
- `entrypoint.d/` files are executable (warning, not error).
- `control_socket` is an absolute path.

For a deeper pre-flight audit (filesystem writability, binary
resolution, runtime version checks, whether a zpinit instance is
already running), use `zpinit --doctor /etc/zpinit/` instead — it's a
superset of `--check-config`.

# Troubleshooting

Symptom-indexed runbook for debugging a live container. Each entry is
what you see, why it happens, and what to do about it.

Start here for anything that reproduces at boot:

```sh
zpinit --doctor          # binaries, runtimes, cgroup detection, live state
zpinit --plan            # the resolved boot plan, without running it
zpctl status --verbose   # per-service state, RSS, CPU, fds, spawn count
```

`--doctor` needs no running instance, so it works in a `docker run
--rm image zpinit --doctor` throwaway as well as via `docker exec`.

---

## The container reports far more CPU or memory than it was given

**Symptom.** `ZPINIT_CPU_COUNT` is the host's core count, an app sizes
its worker pool or heap for a machine it does not have, or a
`replicas = "auto"` service starts many more replicas than the CPU
limit should allow. The boot log carries:

```
level=WARN msg="could not locate this container's own cgroup; CPU/memory figures are UNVERIFIED and may describe the host"
```

**Why.** zpinit resolves its own cgroup from `/proc/self/cgroup` plus
`/proc/self/mountinfo`. The cgroupfs mount root is only the container's
cgroup under `--cgroupns=private`; under `--cgroupns=host` (the default
on cgroup v1 hosts), with the host's `/sys/fs/cgroup` bind-mounted in,
or under some Kubernetes/CRI and LXC layouts it is the host's root
cgroup, which holds no limits. If resolution fails, detection falls back
to `/proc`, which sees the whole machine.

**Check.**

```sh
zpinit --doctor | grep -i cgroup
cat /proc/self/cgroup
grep -E ' cgroup2? ' /proc/self/mountinfo
```

A healthy cgroup v2 container shows `0::/` and a `cgroup2` mount at
`/sys/fs/cgroup`. Seeing `0::/docker/<id>` is fine too, as long as
`--doctor` says the cgroup resolved.

**Fix.** Make the container's cgroup reachable: prefer
`--cgroupns=private`, and don't bind-mount the host's `/sys/fs/cgroup`
over the runtime's own mount. If neither is possible, treat the figures
as unverified — pin `replicas` to a static number instead of `"auto"`,
and set any heap or worker-pool size explicitly rather than deriving it
from `ZPINIT_CPU_COUNT`.

**The same symptom without the warning.** zpinit reads the limits of
the container's own cgroup only. A limit that is set one level up is
not visible there: an ECS task-level CPU or memory size with no
container-level value, Kubernetes pod-level resources on a container
without limits of its own, a limit on an LXC parent. The container's
`cpu.max` and `memory.max` then read `max`, detection falls through to
`/proc`, and the figures describe the machine underneath, with the
cgroup correctly resolved and nothing to warn about. `cat /sys/fs/cgroup/cpu.max
/sys/fs/cgroup/memory.max` showing `max` confirms it. Inside the
container the parent's limit usually cannot be read at all, so the fix
is on the outside: give the container its own limits, or pin `replicas`
and size heaps explicitly as above.

## `ZPINIT_CPU_COUNT` never changes after a quota update

**Symptom.** `docker update --cpus` (or a Kubernetes in-place resize)
lands, but a service that respawns afterwards still sees the boot-time
value.

**Why.** Expected, and visible in the boot log:

```
level=INFO msg="resource watcher not started; no service uses replicas=\"auto\" or reload_on_change"
```

The live resource watcher only runs when something consumes its output.
Polling in every container costs a wakeup per second on the shared host
to track a value that changes about never, so with no `replicas =
"auto"` and no `reload_on_change` service, zpinit detects once at boot
and stops there.

**Fix.** Opt the service in:

```toml
reload_on_change = ["cpu", "memory"]
```

The boot log then shows `watching cgroup limit files for changes`. See
[configuration.md](configuration.md#resources).

A service with `reloadable = false` and neither `reload_signal` nor
`reload_command` is the exception: the watcher runs, but zpinit will
not restart that service to hand it the new values. The log says
`reloadable=false and no reload_signal/reload_command; not restarting`
on each change. It sees the new values the next time it is restarted
by hand or respawns after a crash.

## `ZPINIT_MEMORY_BYTES` is the full container limit although `reserve_memory` is set

**Symptom.** Services see the whole memory limit, and the boot log
carries `reserve_memory is not below the container's memory limit; not
applied`.

**Why.** The reserve is as large as the limit or larger, typically a
`zpinit.toml` shared across a fleet and sized for the big containers.
Subtracting it would leave `0`, and `ZPINIT_MEMORY_BYTES=0` means
"unlimited": services would size themselves for the host and be
OOM-killed. zpinit reports the real limit instead.

**Fix.** Lower `reserve_memory` for that image, or raise the
container's memory limit above it. `zpinit --plan` prints the same
warning without starting anything.

## A service crash-loops to FATAL with EADDRINUSE

**Symptom.** `zpctl status` shows `FATAL`; the log shows every replica
past the first failing to bind.

**Why.** `replicas = N` runs N independent processes. Unless the app
opts into `SO_REUSEPORT`, only the first to bind wins.

**Fix.** `zpinit --doctor` catches the common Node case (needs
≥ 22.12.0 and `server.listen({ reusePort: true })`). For other
runtimes, either enable the equivalent socket option or drop to
`replicas = 1` and scale with more containers. Full detail in
[clustering.md](clustering.md).

## Boot hangs on one service

**Symptom.** Boot stops progressing; later services never start.

**Why.** Filename order is a start order, and each service's `[ready]`
probe gates the next one. A probe that never passes blocks the queue
until `boot_timeout` (default 60s) expires.

**Check.** `zpinit --plan` prints each service's probe and timeouts.

**Fix.** Three independent knobs, in increasing order of tolerance:

- `[ready].timeout` — how long the probe may keep failing.
- `[ready].on_timeout = "continue"` — treat a timed-out probe as ready
  and carry on to the next service.
- `on_boot_failure = "continue"` — keep PID 1 alive even if this
  service never boots, so `docker exec` still works on a broken image.

`on_boot_failure` defaults to `"fail"` on purpose: an orchestrator needs
a container that cannot start to say so. Only relax it for dev images.

## The whole container exits right after a reload

**Symptom.** A `zpctl update` or SIGHUP is followed by clean shutdown.

**Why.** The service named by `exit_code_from` was removed by that
reload, or reached a terminal state on its own. That key means "this
container exists to run that service", so the container follows it down.

**Not** the cause: `zpctl stop`/`restart` on the watched service.
Operator-driven terminal states are explicitly excluded.

**Fix.** Keep the watched service's file in place, or point
`exit_code_from` elsewhere before removing it.

## A reload appears to ignore a file

**Symptom.** You edited a service file, ran `zpctl update`, and nothing
changed.

**Why.** Most likely the file failed to parse or validate and was
skipped. One bad file never aborts the batch, and a running service
whose file is now broken is deliberately left running rather than torn
down over a typo.

**Check.** The skip is reported, with the exact error, by all of:

```sh
zpctl update            # "! 20_worker.toml: skipped (...)" plus a non-zero exit
zpctl reread            # dry-run diff, same reporting
zpinit --check-config /etc/zpinit
```

The daemon also logs it at boot and on SIGHUP.

Two other possibilities: the service has `reloadable = false` (logged as
`config changed but reloadable=false; ignoring`), or the filename starts
with `.` or ends in `.disabled`, both of which the loader skips
silently.

## Services are killed on `docker stop` instead of shutting down cleanly

**Symptom.** The container exits with 137, takes exactly the runtime's
grace period to stop (10s for Docker, 30s for Kubernetes), and services
late in the shutdown order show unclean-shutdown traces on the next
start (redis replaying its AOF, a database recovering). The zpinit log
ends in the middle of the teardown, with no `stop_timeout exceeded`
line.

**Why.** zpinit stops the service files one after another, in reverse
filename order, each with its own `stop_timeout`. The runtime's grace
period covers the whole container. When it runs out, the runtime
SIGKILLs zpinit, and whatever was still draining or had not been
signalled yet is killed with it.

**Check.** `zpinit --plan` prints `shutdown: up to ...`, the upper
bound for the configured services. Compare it, or better the time your
services really take, with `docker stop -t` / `stop_grace_period` /
`terminationGracePeriodSeconds`.

**Fix.** Raise the runtime's grace period to cover the sum, or shorten
the `stop_timeout` of services that do not need the default. See
[configuration.md](configuration.md#shutdown-time-and-the-runtimes-grace-period).

## A process keeps running after its service was stopped

**Symptom.** `zpctl stop NAME` reports the service STOPPED (or it shows
EXITED right after boot), but its process is still there in `ps`, now
a child of PID 1. A restart starts a second copy next to it, often
failing with `address already in use`.

**Why.** zpinit signals a service's process group. A process that
leaves the group is out of reach: one started through `setsid`, or a
daemon that forks into the background and detaches into a session of
its own. What zpinit supervises is then only the short launcher, and
the real process is an orphan nobody stops until the container exits.

**Check.** `ps -eo pid,ppid,pgid,sid,args`: the process has a PGID and
SID of its own rather than the service's PID.

**Fix.** Run the service in the foreground and let zpinit be the
supervisor: `nginx -g 'daemon off;'`, `php-fpm -F`, `redis-server
--daemonize no`, `sshd -D`. Drop `setsid` from service commands.

## A service will not die on stop

**Symptom.** The service stays in STOPPING; the log shows
`stop_timeout exceeded; escalating to SIGKILL` and then
`service did not terminate even after SIGKILL escalation`. `zpctl stop`
exits 1 with `did not stop within timeout (state=stopping)`.

**Why.** A process in uninterruptible kernel sleep (D state) cannot
receive SIGKILL until its syscall returns — typically a wedged NFS or
network mount. zpinit waits a bounded extra window and then abandons
the wait rather than blocking shutdown forever.

**Check.** `cat /proc/<pid>/stat | awk '{print $3}'` — `D` confirms it.
`cat /proc/<pid>/stack` on the host shows where.

**Fix.** Nothing inside the container can force it; resolve the blocked
I/O on the host. zpinit stays responsive meanwhile, and the child dies
with PID 1 when the container exits (the kernel ends every process in
the container along with it).

## `zpctl` says connection refused or permission denied

**Symptom.** `zpctl: connect /run/zpinit.sock: ...` and exit code 2.

**Why and fix**, in order of likelihood:

- **zpinit isn't in supervise mode.** A container started with a CMD
  runs in wrap mode and has no control socket at all. `zpctl` only
  works when zpinit is supervising.
- **Wrong path.** Resolution order is `--socket PATH`, then
  `$ZPINIT_SOCKET`, then `/run/zpinit.sock`. Check
  `control_socket` in `zpinit.toml`.
- **Wrong UID.** The socket is `0600` and every connection is
  additionally gated on `SO_PEERCRED`: the peer's UID must equal the
  daemon's. `docker exec -u root` if the daemon runs as root.
- **Still booting.** The socket comes up before services finish
  booting, but very early requests that add services are refused with
  `supervisor is not running yet`. Retry.
- **A second zpinit removed the socket (0.10.0 and older).** Running
  `zpinit` by hand in a container where it is already PID 1 replaced
  the socket and deleted it again on exit. The supervisor keeps
  running and still reacts to signals (`kill -HUP 1` reloads), but
  `zpctl` only works again after a container restart. Newer versions
  refuse the second start (see below), but only when the running
  supervisor is itself new enough to hold the lock.

## `zpinit: already running`

**Symptom.** `zpinit` exits with status 1 and `already running:
another zpinit holds /run/zpinit.sock.lock`.

**Why.** zpinit was started without a command while another instance
is supervising on the same control socket, usually by typing `zpinit`
in a shell inside the container. A second supervisor would rerun
`entrypoint.d`, start every service again, and cut the first one off
from `zpctl`, so it stops before doing any of that. The supervisor
holds a kernel lock on `<control_socket>.lock` for as long as it
runs; the lock is released when the process dies, so a leftover lock
file never blocks a start.

**Fix.** Use `zpctl` to talk to the running supervisor. To look at the
configuration without starting anything, use `zpinit --plan`,
`zpinit --check-config DIR` or `zpinit --doctor`. Two supervisors on
purpose need distinct `control_socket` paths.

## `zpctl upgrade` was refused

**Symptom.** `zpctl upgrade` exits 1 with `upgrade refused: ...` or
`upgrade not possible right now: ...`. Either way the running zpinit
is untouched and every service is as it was.

**Why and fix, by message.**

- `not possible right now: ...; try again`: something was in flight
  (a reload, a service still booting or stopping, another `zpctl`
  command, a readiness probe). Run it again. Right after a `zpctl
  update` that added services, wait until they are `RUNNING`.
- `the configuration on disk is not the one that is running`: a file
  was edited and not applied. The message lists which. Run `zpctl
  update`, or revert the edit, then upgrade. `zpctl reread` shows the
  same difference.
- `... changed (reloadable = false ...)`: the file of a service that
  is exempt from reloads was edited. `zpctl update` will not apply
  that, so the upgrade stays blocked until the file is reverted.
- `did not pass the pre-flight check: ...`: the file at the path is
  not a zpinit that can take over from this one. The text after the
  colon is what the new binary said. `flag provided but not defined:
  -upgrade-check` means it is a zpinit older than the upgrade feature;
  `exec format error` means the wrong architecture; `does not accept
  ...` names a service file the new version rejects (`<new binary>
  --check-config /etc/zpinit` shows the details), or the command line
  zpinit was started with, when the new version has dropped one of
  its flags. That last case needs a container restart with the new
  command line; it cannot be upgraded in place.
- `... would be killed by the upgrade`: zpinit is not PID 1 here and
  the named services carry the parent-death signal. Set `pdeathsig =
  false` in their files, `zpctl update`, then upgrade.
- `nothing to do` although a new binary was installed: the old file
  was moved aside rather than replaced, and zpinit followed it. Name
  the new file: `zpctl upgrade /usr/local/bin/zpinit`.

## An upgrade failed after it started

**Symptom.** `zpctl upgrade` exits 1 with `upgrade failed and was
rolled back; zpinit <old version> is still running: <reason>`.

**Why.** The new binary passed the pre-flight check and then could not
take over. It handed PID 1 back to the previous binary, which resumed
with every service still running. Nothing was restarted.

**Check.** `zpctl status` works and shows the same PIDs as before. The
container log has the new binary's error (`could not take over from
the previous zpinit`). `ps` now lists PID 1 under a number instead of
`zpinit`: the previous binary was started from an open descriptor, and
that is its name until the next upgrade or restart. It is cosmetic.

**Fix.** Report the reason; it is a bug in the new binary. Put the
previous binary back on disk so the next container start and the
running process agree.

**Symptom.** The message is `upgrade FAILED and could not be rolled
back`, the log says `zpinit is running DEGRADED`, and `zpctl` gets
connection refused.

**Why.** Neither binary could take over. zpinit chose to stay alive as
a bare init over exiting, because exiting ends every process in the
container. The services are running but nothing restarts them and
there is no control socket.

**Fix.** Restart the container when the workload allows it. `docker
stop` still works: zpinit asks every process to terminate, waits up to
10 seconds, and exits.

## `zpctl status` shows EXITED, not STOPPED

Both are terminal, and the difference is the cause. `STOPPED` means an
operator stopped it (`zpctl stop`, or the stop half of a restart).
`EXITED` means the process ended on its own under a policy that does not
restart it — normal for `restart = "never"` one-off workers. `FATAL`
means the crash budget was exhausted.

## Captured `zpctl` output contains `^[[32m` or `\x1b[...m`

**Symptom.** A CI log or a file with `zpctl status`, `cat`, `reread`
or `update` output shows escape sequences, or a parser trips over them.

**Why.** `zpctl` colours its output when stdout is a terminal.
`docker exec -t` (and `kubectl exec -t`) allocate one, so the output
counts as interactive even though a machine is reading it.

**Fix.** Drop the `-t`, or set `NO_COLOR=1`, or pass
`zpctl --color=never status`. For a machine consumer, prefer
`zpctl status --json`, which is never coloured.

## A replicated service logs everything into one file

**Symptom.** `replicas = 4`, one log file, interleaved output.

**Why.** Intended default: replicas share the log path unless you ask
otherwise. Linux `O_APPEND` is atomic below `PIPE_BUF` (typically 4096
bytes), so line-sized writes do not tear.

**Fix.** Put `{index}` in the path for per-replica files:

```toml
[log]
stdout = "/var/log/worker-{index}.log"
```

`zpinit --doctor` prints the expansion so you can confirm before boot.

## zpinit is not PID 1

The first log line is `msg="zpinit starting" version=... pid=N
context=container`.
zpinit always reaps its own children; being PID 1 only adds reaping of
orphans (processes whose parent died, reparented to PID 1). So:

- **Under another init that reaps** (tini, `docker run --init`,
  systemd, a VM init): fine, that init reaps the orphans.
- **Under a PID 1 that does not reap** (a shell script, an app as
  ENTRYPOINT running zpinit as a child): orphans pile up as zombies.
  Make zpinit the ENTRYPOINT instead.
- **Wrap mode without `--init`:** zpinit execs the CMD, so the CMD is
  PID 1 and zpinit is gone. If the CMD does not reap, add `--init` (or
  `ZPINIT_INIT=1`) to keep zpinit resident above it.

## `/proc/1/environ`: Permission denied, as root

**Symptom.** Root inside the container cannot read PID 1's `/proc`
entries (`cat /proc/1/environ`, `readlink /proc/1/exe`), or a tool that
looks there warns, for example facter: `Unable to getenv for pid 1,
'Permission denied @ rb_sysopen - /proc/1/environ'`. It only shows in
containers that have a service with `user` or `group`.

**Why.** In v0.9.0 and earlier, starting a child under another identity
left zpinit marked non-dumpable, and a non-dumpable process is readable
in `/proc` only with `CAP_SYS_PTRACE`, which root in a container does
not have by default. Nothing is broken beyond the read; services run
normally.

**Fix.** Upgrade: later versions keep PID 1 readable. If it still
happens there, zpinit was started non-dumpable by the kernel (a binary
root cannot read, or `fs.suid_dumpable`), which zpinit leaves alone;
see [security.md](security.md).

## A warning about `machine.json` in a container

**Symptom.** `machine settings file present but zpinit is not the
kernel's init; ignoring it`.

**Why.** `/run/zpinit/machine.json` is how a microVM's guest init hands
settings to zpinit. It is read only when zpinit is the kernel's init
(machine mode); in a container it is never read. Usually an image built
from a VM root filesystem, or a bind mount that brought it along.

**Fix.** Nothing is wrong; remove the file to silence the warning.

## A microVM resets immediately on stop, or never stops

The host's graceful stop is Ctrl+Alt+Del, which zpinit turns into
SIGINT by calling `reboot(CAD_OFF)` as its first act. Check the serial
log:

- `could not route Ctrl+Alt+Del to zpinit`: the call failed, so the
  kernel resets the machine on the spot.
- `context=container` on a machine you expected to be in machine mode:
  zpinit is not PID 1 of the kernel's PID namespace (something else is
  init, or it runs in a namespace).
- No `zpinit: reset` line after the stop: the guest did not end through
  zpinit (a kernel panic, or something called `reboot(2)` itself).
- A stop that takes exactly `stop.timeout`: a service or the CMD
  ignored its stop signal and was killed at the deadline. In supervise
  mode zpinit warns at boot when the services' worst-case stop exceeds
  the machine's stop timeout: one `stop_timeout` plus 5 s per service
  file, because files stop one after another. A supervise stop cut off
  there ends with `cause=stop status=1`.

## A microVM's workload dies of SIGKILL

**Symptom.** The reset line reads `signal=SIGKILL`, or a service's
`last_exit` is `signal:killed`.

**Check.** `oom=1` on the reset line, `oom_killed` in `zpctl status`,
or a `killed by the kernel's OOM killer` warning means the machine ran
out of memory: give it more, or lower the workload's heap or worker
count. Without the marker the kill came from somewhere else, most often
the stop deadline (`stop timeout elapsed; SIGKILL` /
`stop_timeout exceeded; escalating to SIGKILL` in the log). A worker
process forked by a service is not covered: look for `Killed process`
in `dmesg` inside the machine.

## `reboot` or `poweroff` inside a microVM does nothing

**Symptom.** `System has not been booted with systemd as init system
(PID 1). Can't operate.`, and the machine stays up.

**Why.** On systemd-based images (Ubuntu, Debian) `reboot`, `poweroff`
and `halt` are `systemctl`, which only talks to systemd. zpinit is PID
1, so nothing answers.

**Fix.** Use `zpctl shutdown` (supervise mode), `kill 1`, or busybox
`reboot`/`halt`/`poweroff`: each is a graceful stop, and the host's
restart policy decides whether the machine comes back. `reboot -f`
resets the machine at once, without the teardown or the reset line. See
[machine-mode.md](machine-mode.md#reboot-halt-and-poweroff-inside-the-machine).

## A parked microVM

**Symptom.** zpinit logs `machine parked; rescue mode`, usually after
the bringup init's own failure report on the console.

**Why.** Bringup failed (`machine.json`'s `rescue.step` says where), or zpinit could not use
`machine.json` (`step=zpinit`, with the decode error). The machine
stays up with no workload so it can be inspected over exec, then
stopped; the stop ends with `zpinit: reset intent=shutdown
cause=parked`. See [machine-mode.md](machine-mode.md#rescue).

## Logs are missing entirely

`log.stdout` / `log.stderr` default to `inherit`, meaning the service
writes to the container's stdout/stderr and shows up in `docker logs`.
If you set a file path instead, that output leaves `docker logs` and
goes only to the file — `zpctl tail NAME` reads it back.

zpinit creates the parent directory, but refuses a symlink at the leaf
(`O_NOFOLLOW`) and anything that is not a regular file. Both surface as
a spawn error naming the path.

With `[log] dir` set in `zpinit.toml`, every service that does not
say otherwise logs to `<dir>/<name>.log` and `<dir>/<name>.err.log`,
so an empty `docker logs` is expected there. `zpinit --plan` prints
each service's resolved destinations.

## A log directory or log file is only readable by root

**Symptom.** A directory zpinit created for a `[log]` path is `0700`,
or a log file is `0600`, instead of `0755` / `0644`. A non-root
service or a log shipper gets `permission denied` on it.

**Why.** Versions up to 0.10.0 bound the control socket while the
first services were already starting. The bind tightens the process
umask for an instant, and a log directory or file created in that
instant kept the tight mode. It happened on a small share of boots. On
a volume the mode outlives the container, so the symptom can show up
long after the boot that caused it.

**Fix.** `chmod 755` the directory and `chmod 644` the files once.
Current versions bind the socket before any service is spawned and
create both with the ordinary modes; an existing directory or file is
never re-chmodded.

## A log file suddenly got small, or lines are missing around a rotation

**Why.** zpinit rotates log files by size (`[log] max_size`, 50MiB by
default) and, if `max_age` is set, by time: the content moves to `<path>.1` and the file is truncated in
place. Lines the service wrote in the instant between the copy and the
truncate are lost; that window is inherent to rotating a file another
process holds open.

**Check.** The boot log carries `log rotated path=...` for each
rotation. `log rotation ... backup failed, truncated without one`
means the copy could not be written, usually a full disk. `compress
failed, backup kept uncompressed` leaves a plain `<path>.1` behind.

**Fix.** Nothing, if the size limit is what you want. To let logrotate
own a file instead, set `max_size = 0` and `max_age = 0` for that service (or globally)
and use logrotate's `copytruncate` mode; its default rename mode does
not work, because the service keeps writing to the renamed file.

---

## Reporting a problem

Include `zpinit --version`, `zpinit --doctor` output, the boot banner
line, and `zpctl status --verbose`. Between them they pin down the mode,
the resolved resource budget, and every service's state.

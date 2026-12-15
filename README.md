# zpinit

> One static Go binary that runs as PID 1 in your Docker container.
> Replaces:
> 
> - **tini**
> - **`docker-entrypoint.sh`**
> - **supervisord**
> - **PM2**
> 
> ~3 MB, no Python, no runtime dependencies.

![zpinit: run containers the way you want. Three Docker use cases, one binary.](docs/modes.jpg)

## What zpinit solves

Every container image needs the same three pieces of plumbing:

- **A zombie reaper** so orphans don't pile up under PID 1. Today
  that's tini, dumb-init, or hope.
- **A `docker-entrypoint.sh`** that runs migrations, fixes permissions,
  renders config from env, then `exec`s the real CMD.
- **A process supervisor** for images that run more than one thing
  (php-fpm + nginx, redis + worker). Today that's supervisord (~30-50 MB 
  of Python), or PM2 in front of Node.

Three tools, three config formats, three mental models. zpinit folds all three jobs into one static binary with one TOML schema.

## Teach your AI agent zpinit

zpinit ships an [Agent Skill](skills/zpinit/SKILL.md). One command
installs it into Claude Code and other skills-compatible agents:

```sh
npx skills add 0ploy/zpinit
```

The skill teaches the agent what zpinit is, how to copy it into an
image, when each of the three modes applies, how to write service
TOML, and the `zpctl` workflow, so it writes correct Dockerfiles and
configs without you pasting docs into the prompt.

## Try it in 30 seconds

```sh
docker run -tid --name zpinit ghcr.io/0ploy/zpinit

docker exec -it zpinit bash

apk add --no-cache nginx

cat > /etc/zpinit/services/10_nginx.toml <<'EOF'
command = ["/usr/sbin/nginx", "-g", "daemon off;"]
restart = "always"
EOF

zpctl reread       # diff preview
zpctl update       # apply
zpctl status       # nginx -- RUNNING

curl -I http://localhost
```

The published image runs zpinit as PID 1 with no services configured:
the control socket is up, `zpctl` works, and the container stays alive.
Once your service set is right, bake the TOML into your own image.

## The three modes

zpinit detects the mode from your CMD at startup. Same binary, three
behaviors, no mode flag.

| Mode                                            | When zpinit picks it          | Replaces                |
| ----------------------------------------------- | ----------------------------- | ----------------------- |
| [1. Single Process](#1-single-process-mode)     | CMD provided, no setup needed | tini                    |
| [2. Setup, then Run](#2-setup-then-run-mode)    | CMD provided, `entrypoint.d/` populated | `docker-entrypoint.sh` |
| [3. Manage Services](#3-manage-services-mode)   | No CMD, `services/` populated | supervisord, PM2        |

Two things sit across the modes rather than adding to them. `--init`
makes modes 1 and 2 fork the CMD and stay resident above it instead of
exec'ing it. And when zpinit is the kernel's own init (a microVM), it
runs the same three modes in [machine mode](#as-the-kernels-init-microvms).

### 1. Single Process Mode

zpinit validates config, then `syscall.Exec`s your CMD. The CMD takes
over as PID 1; zpinit is gone after the exec.

*Example Dockerfile:*
```dockerfile
FROM alpine:latest
COPY --from=ghcr.io/0ploy/zpinit:latest /usr/local/bin/zpinit /usr/local/bin/
COPY zpinit.toml /etc/zpinit/zpinit.toml
COPY my-app /usr/local/bin/
ENTRYPOINT ["zpinit"]
CMD ["my-app", "--port", "8080"]
```

Why use zpinit here at all? You want env vars baked into the image
(via `[env]` in `zpinit.toml`) that travel via the spawn path: visible
to the CMD, **not** visible to `docker exec`. Useful for build-time
defaults you want shielded from interactive shells.

*Example `/etc/zpinit/zpinit.toml`:*
```toml
[env]
API_KEY   = "xxxxxxxxxxxxx"
LOG_LEVEL = "info"
```

If your workload doesn't reap its own children, add `--init` (or set
`ZPINIT_INIT=1`): zpinit then forks the CMD instead of exec'ing it and
stays resident above it, the way tini does. It reaps every orphan,
forwards signals to the CMD's process group, turns SIGTERM/SIGINT/
SIGQUIT into a graceful stop that SIGKILLs after
`default_stop_timeout`, and exits with the CMD's status (128+N if a
signal killed it). The default stays exec, because forking changes the
workload's PID.

```dockerfile
ENTRYPOINT ["zpinit", "--init"]
CMD ["my-app", "--port", "8080"]
```

### 2. Setup, then Run Mode

zpinit runs every executable in `/etc/zpinit/entrypoint.d/` in
lexicographic order (each with `entrypoint_script_timeout` applied),
drains zombies between steps, then `syscall.Exec`s your CMD (or forks
it, with `--init`). A non-zero exit aborts boot unless
`entrypoint_on_failure = "continue"`.

*Example Dockerfile:*
```dockerfile
FROM node:20-alpine
WORKDIR /app
COPY --from=ghcr.io/0ploy/zpinit:latest /usr/local/bin/zpinit /usr/local/bin/
COPY entrypoint.d/  /etc/zpinit/entrypoint.d/
COPY package.json package-lock.json ./
RUN npm ci --omit=dev
COPY dist/ ./dist/
ENTRYPOINT ["zpinit"]
CMD ["node", "./dist/server.js"]
```

*Example `entrypoint.d/10-migrate.sh`:*
```sh
#!/bin/sh
set -eu
node ./dist/migrate.js
```

Each script is a regular executable in any language with a shebang.
They run sequentially in filename order; the next one (and the CMD)
won't start until the previous exits 0. Scripts can write `key=value`
lines to `/run/zpinit/env` to propagate variables to later scripts or
the CMD. Files starting with `.` or ending in `.disabled` are skipped
silently; non-executable files are skipped at runtime and surfaced as
a warning by `--check-config`.

### 3. Manage Services Mode

zpinit reads `/etc/zpinit/services/*.toml`, starts each service in
filename order, uses readiness probes to gate the next start, and
stays as PID 1: it reaps, restarts on crash with capped-exponential
backoff, applies live config reloads, and handles graceful shutdown.

*Example Dockerfile:*
```dockerfile
FROM ubuntu:24.04
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    nginx php8.3-fpm \
 && rm -rf /var/lib/apt/lists/*
COPY --from=ghcr.io/0ploy/zpinit:latest /usr/local/bin/zpinit /usr/local/bin/
COPY --from=ghcr.io/0ploy/zpinit:latest /usr/local/bin/zpctl  /usr/local/bin/
COPY services/ /etc/zpinit/services/
EXPOSE 80
ENTRYPOINT ["zpinit"]
# No CMD: supervise mode.
```
*Example `services/10_php-fpm.toml`:*
```toml
command = ["/usr/sbin/php-fpm8.3", "-F"]
restart = "always"

[ready]
command  = ["sh", "-c", "test -S /run/php/php8.3-fpm.sock"]
interval = "200ms"
timeout  = "10s"
```

`[ready]` is optional; without it, a service is "ready" the instant it
spawns. `[log]` redirects fds at spawn time. Default `inherit` writes
to the container's stdout/stderr (the right answer for almost
everything); a file path is opened with `O_APPEND|O_NOFOLLOW` and
rotated by size. `[log] dir` in `zpinit.toml` gives every service a
log file without editing the service files; see
[configuration.md](docs/configuration.md#service-logs).

**Reload without restart.** `SIGHUP` or `zpctl update` re-reads the
config dir, diffs against the running set, and applies adds, removes,
and restarts (per-service `reloadable = false` opts out). `zpctl
reread` previews the diff without applying.

Service files are parsed and validated independently: one malformed
file (a stray `replicas = ""`, an unknown key) is skipped with its
error while every valid service still loads. Boot and SIGHUP log the
skip and continue; `zpctl update` / `reread` report it and exit
non-zero so Puppet/CI notice. See [docs/configuration.md](docs/configuration.md).

**The container outlives the services.** Once boot has completed,
nothing a service does ends the container: a crash, a crash-loop into
`FATAL`, an operator `zpctl stop`, even every service stopped at once
all leave zpinit resident as PID 1, so `docker exec` and `zpctl` keep
working on a container whose app is broken. That independence is the
main reason to supervise instead of running the app as CMD. If you do
want one service to own the container's lifetime (a one-off task that
needs sidecars, say), set `exit_code_from = "<service>"` in
`zpinit.toml`: zpinit then exits with that service's code when it ends
*on its own*. Restarting or stopping it with `zpctl` still doesn't take
the container down; `zpctl shutdown` is how you do that on purpose.

**Boot failure is fatal by default.** If a service can't reach
`RUNNING` (and pass its `[ready]` probe) within `boot_timeout`, zpinit
tears everything down and exits 1, so an orchestrator sees a container
that couldn't start instead of one idling while it looks healthy. Set
`on_boot_failure = "continue"` on a service to opt out: the failure is
logged, the service stays visible in `zpctl status`, later services
still boot, and PID 1 keeps running. That's what you want in a dev
image, where `docker exec` and `zpctl restart <service>` are how you
repair a broken app in place.

For runtime reloads (the running config on disk hasn't changed, but
you want the service to re-read it), use `zpctl reload <service>`.
Per-service `reload_signal` (e.g. `"HUP"` for nginx) or
`reload_command` (e.g. `["/usr/sbin/nginx", "-s", "reload"]`) tells
zpinit how to nudge the running process; absent both, the verb
falls back to a full stop+start. Combine with `reload_on_change =
["cpu", "memory"]` and zpinit fires the same reload action
automatically whenever the cgroup limit moves.

See [docs/configuration.md](docs/configuration.md) for the full TOML
schema: env precedence, `cwd`, `user`/`group`, backoff tuning, stop
signals, `on_boot_failure`, `exit_code_from`, and per-service `[env]`.

#### 3.1 Node.js Clustering (replaces PM2)

Add `replicas = N` to any service to run N supervised copies of the
same command. Each replica is a first-class child with its own PID,
log file, crash budget, and `zpctl` row. For listener workloads, the
app opts into kernel-level port sharing via `reusePort: true`, and the
kernel load-balances connections across the replicas. No master
process, no daemon-of-daemons.

*Example `services/30_api.toml`:*

```toml
command = ["node", "/app/server.js"]
replicas = 4

[log]
stdout = "/var/log/api.log"            # all 4 replicas share this file
# stdout = "/var/log/api-{index}.log"  # opt-in: api-0.log .. api-3.log
```

*Example `app/server.js`:*
```js
// requires Node.js 22.12.0+
server.listen({
  port: 3000,
  reusePort: true,  // ← required: lets all replicas share this port
});
```

Without `reusePort: true`, only the first replica binds the port; the
rest crash with `EADDRINUSE` and the supervisor loops them to FATAL.
`zpinit --doctor` catches the most common cause (Node below 22.12.0
with `replicas > 1`) pre-boot.

See [docs/clustering.md](docs/clustering.md) for the full PM2
comparison table, per-runtime examples (Node, Bun, Deno, Python, Go),
migration guide, and the rolling-reload caveat.

#### 3.2 Auto-scaling replicas

Set `replicas = "auto"` and zpinit picks the count from the
detected CPU budget. `docker update --cpus N` (or Kubernetes
in-place pod resize) rescales the live workload — zpinit spawns
new replicas in filename order and stops the highest-indexed
extras on shrink.

*Example `services/30_worker.toml`:*

```toml
command = ["/usr/bin/sidekiq"]
replicas         = "auto"        # natural target = detected CPU count
replicas_min     = 2             # floor (optional)
replicas_max     = 16            # ceiling (optional)
reload_on_change = ["cpu"]       # restart kept replicas on cpu change
                                 # (defaults to ["cpu","memory"] when omitted)
```

`replicas_min` doubles as a way to push the count *above* the CPU
number when you want it (I/O-bound queue workers: 16 sidekiqs on a
2-CPU box). zpinit also injects `ZPINIT_CPU_COUNT`,
`ZPINIT_CPU_QUOTA`, and `ZPINIT_MEMORY_BYTES` into every service's
env — nginx workers, JVM `-Xmx`, Node cluster fork counts can read
them. `replicas = "auto"` implies the running replicas restart on
each rescale to pick up the new env; opt out for stateless workers
with `reload_on_change = []`.

The values are detected once at boot. zpinit only keeps *watching*
CPU/memory for live changes when a service asks for it — `replicas =
"auto"` or a non-empty `reload_on_change`. Containers with neither
skip the watcher entirely; the ones that do watch use inotify on the
cgroup limit files and sleep until a quota actually moves, so a host
running hundreds of them pays nothing at idle either way.

See [docs/clustering.md § Auto-scaled replicas](docs/clustering.md)
and the `[resources]` block in
[docs/configuration.md](docs/configuration.md).

## As the kernel's init (microVMs)

zpinit can also be PID 1 of a whole machine: a Firecracker microVM
whose guest init hands over to it, or anything booted with
`init=zpinit`. It detects this on its own (PID 1 in the kernel's
initial PID namespace) and switches to **machine mode**: Ctrl+Alt+Del
becomes a graceful stop, the machine ends with sync and reboot instead
of an exit (which would panic the kernel), the wrap-mode CMD always
runs as a child, and an optional host-only exec listener on vsock
replaces `docker exec`. The mode still comes from the CMD: supervise
mode runs the image's own services, wrap mode its CMD. There is no
flag; in a container none of it can switch on. Inside the machine,
busybox `reboot`/`halt`/`poweroff` and `zpctl shutdown` stop it
gracefully, and the host's restart policy decides whether it comes
back; systemd's `reboot` cannot reach zpinit. See
[docs/machine-mode.md](docs/machine-mode.md).

## Boot banner

Every zpinit start emits one line to stderr (visible in `docker logs`)
before dispatch:

```
[zpinit 0.8.0] context=container mode=supervise services=4 cpu=8 memory=8GiB
```

`context=` is `container`, or `machine` when zpinit is the kernel's
init. Mode 1 (wrap) shows `argv=` instead of `services=`, preceded by
`init=fork` with `--init`. Set
`ZPINIT_NO_BANNER=1` if a noise-sensitive workload needs a clean
stderr stream.

## Operator commands (zpctl)

`zpctl` talks to zpinit over `/run/zpinit.sock` (bound `0600`, gated by
`SO_PEERCRED`: only processes running as the daemon's UID can issue
commands; non-root services in the same container cannot). State names
match supervisorctl exactly.

```sh
zpctl status [--verbose] [--json] [NAME[/N]...] # states; --verbose adds rss/cpu/fds/spawns; --json = NDJSON
zpctl start [--wait] NAME[/N] | all  # --wait blocks until RUNNING and [ready] passed
zpctl stop [--no-wait] NAME[/N] | all  # returns once stopped; container stays up, even with 'all'
zpctl restart [--wait] NAME[/N] | all
zpctl reload NAME[/N] | all   # in-place: reload_signal/_command or stop+start
zpctl signal NAME[/N] HUP     # arbitrary signal (lower-level than reload)
zpctl pid [NAME[/N]]          # zpinit's PID, or a service replica's
zpctl ready [NAME[/N]...]     # exit 0 iff selected services are Running and [ready] passed
zpctl resolve NAME            # source TOML path + enabled state, as JSON
zpctl cat NAME...             # the service's source TOML file, as it is on disk
zpctl tail [--follow|-f] NAME[/N] # last 8KB; --follow streams new lines (Ctrl-C to stop)
zpctl update [NAME...]        # apply config changes (= SIGHUP); NAME = scoped to those services
zpctl reread                  # dry-run config diff
zpctl shutdown                # stop every service and exit PID 1 (ends the container)
zpctl upgrade [PATH]          # switch zpinit to the binary now on disk; services keep running
zpctl completion bash         # print the Tab completion script for bash
zpctl help                    # all commands; zpctl COMMAND --help for one
zpctl                         # on a terminal: a prompt, see below
```

`NAME` selects a service (all its replicas if `replicas > 1`); `NAME/N`
selects replica `N`. supervisord's `group:process` target syntax is also
accepted: `NAME:*` (and `NAME:NAME`) select every replica, and
`NAME:NAME_N` selects replica `N`. `zpctl` translates these to the
native forms client-side, so they work against any running `zpinit`
version.

The socket is resolved from `--socket PATH`, else the `ZPINIT_SOCKET`
environment variable, else `/run/zpinit.sock`. Set `ZPINIT_SOCKET` once
(e.g. for a config-management tool that shells out to `zpctl`
repeatedly) instead of passing `--socket` on every call.

### Prompt

`zpctl` without a command, on a terminal, opens a prompt, as
`supervisorctl` does. It shows the status and then runs one command
per line, each exactly as `zpctl COMMAND` would:

```
$ zpctl
web                              RUNNING   pid 14, uptime 0:12:03
mysql                            RUNNING   pid 22, uptime 0:12:03
zpctl> restart web
web: restarted
zpctl> tail -f mysql
```

- Tab completes commands, options and service names, the arrow keys
  go through the commands typed in this session.
- Ctrl-C ends the running command (`tail -f`, or a `stop` that waits)
  and drops a half-typed line. It does not leave the prompt, and a
  stop that zpinit already has keeps going.
- `exit`, `quit` or Ctrl-D leave. The exit code is 0, whatever the
  commands returned: a script that needs exit codes runs
  `zpctl COMMAND`.
- `--socket` and `--color` are given once, to `zpctl` itself.

Without a terminal on both stdin and stdout (a script, a pipe,
`docker exec` without `-t`), or with `TERM=dumb`, a bare `zpctl`
prints the help and exits 1, as before. A terminal is all zpctl can
see: `docker exec -t` without `-i` has one, so there a bare `zpctl`
waits at a prompt nobody can type into.

### Colour

On a terminal, `zpctl` colours its output:

- `status`: the state column (green `RUNNING`, red `BACKOFF` and
  `FATAL`, yellow `STOPPED` and `EXITED`, cyan while starting or
  stopping).
- `cat`: the `# PATH` header above each file stands out and TOML
  comments are dimmed, as in `systemctl cat`.
- `reread` and `update`: the `+` / `-` / `~` markers (green, red,
  yellow), and the whole line of a skipped file (`!`) in red.
- Error messages are red.

Piped or redirected output is never coloured, so scripts see the same
bytes as before; `status --json`, `resolve`, `pid` and `tail` output is
never touched. `--color auto|always|never` overrides the detection,
e.g. `zpctl status --color=always | less -R`; `auto` also honours
`NO_COLOR` and `TERM=dumb`.

`zpctl completion bash` prints a Tab completion script: commands and
their options, and the names of the running services (`NAME`, `NAME/N`
for replicas, `all`), asked from zpinit at the moment you press Tab.
Without a running zpinit it completes commands and options only. It
needs bash 4 or newer and nothing else; the bash-completion package is
not required. Load it for every interactive shell in an image:

```dockerfile
RUN zpctl completion bash > /etc/zpctl-completion.bash \
 && echo '. /etc/zpctl-completion.bash' >> /etc/bash.bashrc
```

`/etc/bash.bashrc` is the Debian and Ubuntu path; RHEL-family images
use `/etc/bashrc`, Alpine reads every `/etc/bash/*.sh`. A `docker exec
-it ... bash` is not a login shell, so `/etc/profile.d` is the wrong
place. To try it in the current shell: `source <(zpctl completion
bash)`.

`zpctl` exit codes are stable so a machine consumer can branch on them:
`0` success, `1` operation failed, `2` daemon unreachable (the socket
isn't there or the connection broke), `3` unknown service (a consumer
can treat this as "stopped/absent" rather than a hard error).

`zpctl status --json` emits one compact JSON object per line (NDJSON,
one per replica): `name`, `service`, `replica_index`, `state`, `pid`,
`uptime_seconds`, `total_spawns`, and `last_exit` (with `oom_killed`
when a microVM's OOM killer ended the process). Add `--verbose` to
include the `/proc`-derived `rss_bytes`, `cpu_seconds`, and `fds` for
live processes. Plain `--json` stays lock-only and cheap to poll.

`zpctl start --wait` (and `restart --wait`) block until the service is
actually up: `RUNNING` with its `[ready]` probe passed, bounded by
`boot_timeout` and the probe's `timeout`. A service that crash-loops to
`FATAL` or never passes readiness returns a non-zero exit, so a deploy
or provisioning step doesn't mistake "spawned" for "converged".

`zpctl stop` returns once the service has stopped, like `supervisorctl
stop` and `systemctl stop`: it sends `stop_signal`, and a process still
alive after `stop_timeout` gets SIGKILL, so the wait is bounded and
whatever comes next (a restore that replaces the service's files) finds
the service down. `stop all` signals every service first and returns
when the slowest one is down. `stop --no-wait` returns as soon as the
stop is queued. The answers read `NAME: started`, `NAME: stopped`
(`NAME: stopping` with `--no-wait`) and `NAME: restarted`; a script
should still decide by the exit status, not the text.

`zpctl resolve NAME` prints the source file for a service even when it
is parked with the `.disabled` convention (the running config only
knows enabled services), so a provisioning tool can locate the TOML
without reimplementing zpinit's name resolution. Output is one JSON
line: `{"name","path","enabled"}`.

`zpctl cat NAME...` prints that file itself, preceded by a `# PATH`
line (`systemctl cat` style; a parked file is marked `(disabled)`).
It shows the file as it is on disk now, which is not necessarily what
the running service was started from: `zpctl reread` tells you whether
the two differ.

`zpctl update NAME [NAME...]` applies only the named services'
add/remove/restart actions instead of the whole-directory diff, so
toggling one service can't incidentally start or stop unrelated
services whose files changed out of band. Global `[env]` changes are
deferred (they would restart every reloadable service); run `zpctl
update` with no arguments to apply those.

`zpctl ready` is the scheduler-friendly "is this container's stack
up?" check: 0 if every service is `RUNNING` and its `[ready]` probe
passed (or it has none), non-zero with per-service reasons in the
body otherwise.

`zpctl status --verbose` adds the data operators reach for during
triage: resident memory (`rss=`), accumulated CPU time (`cpu=`),
open fd count (`fds=`), lifetime spawn count (`spawns=`), and
last-exit reason. The data is read from `/proc/<pid>/` on demand;
this is a human-driven command, not a polling target.

`zpctl tail --follow` keeps the connection open and streams new
log lines as they're appended, including across logrotate-style
file rotation (detected by inode change). Ctrl-C or any client
disconnect ends the stream cleanly.

`zpctl upgrade` switches the running zpinit to a new binary without
restarting the container or any service. Put the new binary where the
old one was (write it next to it and rename it over; zpinit does not
download anything) and run the command: zpinit checks the new binary,
hands it its state and replaces itself with it. It stays PID 1, the
services keep their PIDs. Exit `0` means upgraded, or already running
that binary (so a config management tool can run it on every pass);
`1` means refused, with the reason, and the running zpinit untouched.
It is for containers that should not be restarted for a zpinit update;
the image still has to carry the new version, or the next container
start brings the old one back. What it checks, what it refuses and
what can go wrong:
[docs/architecture.md](docs/architecture.md#in-place-upgrade).

## Validate before deploy

```sh
zpinit --check-config /etc/zpinit/   # TOML + schema validation
zpinit --plan         /etc/zpinit/   # resolved boot plan (dry-run, no exec)
zpinit --doctor       /etc/zpinit/   # superset: binaries, runtimes, live state
```

`--check-config` parses everything, applies defaults, validates, and
either prints a one-line OK or every error in a single pass. A service
file that fails to parse or validate is reported as `skipped` and
forces a non-zero exit, while the other valid files are still checked.

`--plan` goes further: loads the same config, detects the CPU /
memory budget, resolves `replicas = "auto"` against that snapshot,
expands per-replica log paths, and prints the resolved boot plan
that would have been used. No exec, no spawn, no entrypoint.d
execution. CI scripts can diff this output across image versions
to catch unexpected boot-plan drift; operators new to a config
get one place to see what's actually going to happen. It ends with
the upper bound for a shutdown, the figure the runtime's stop grace
period has to be sized against (see
[configuration.md](docs/configuration.md#shutdown-time-and-the-runtimes-grace-period)).
`[env]` values are printed as they are, so a plan in a CI log shows
whatever was put there.

`--doctor` extends `--check-config` with runtime checks: it resolves
each `command[0]` on PATH (or as an absolute path), surfaces runtime
versions, warns when a node service has `replicas > 1` with Node below
22.12.0 (the [clustering EADDRINUSE](docs/clustering.md) case), and
reports whether a zpinit instance is already attached to the control
socket. It also reports whether zpinit could locate the container's own
cgroup: when it cannot, the detected CPU/memory figures may be the
host's, which is a FAIL if any service uses `replicas = "auto"`. Add
`--doctor-quiet` to print only WARN and FAIL rows, which is what you
want from a CI gate or a `HEALTHCHECK`. Exit 0 on green, 1 on FAIL, 2 on
WARN-only.

`zpinit --version` prints the build version and exits; the same string
appears in the boot banner.

## Learn more

- [docs/why.md](docs/why.md): motivation, design decisions, non-goals.
- [docs/configuration.md](docs/configuration.md): full TOML schema and validation rules.
- [docs/clustering.md](docs/clustering.md): replicas, reusePort, PM2 comparison and migration.
- [docs/architecture.md](docs/architecture.md): packages, state machine, reload internals.
- [docs/security.md](docs/security.md): threat model, control socket, env injection.
- [docs/troubleshooting.md](docs/troubleshooting.md): symptom-indexed runbook for live containers.
- [docs/machine-mode.md](docs/machine-mode.md): zpinit as the kernel's init in a microVM: detection, `machine.json`, teardown, reset line, rescue, vsock exec.
- [docs/development.md](docs/development.md): build, test, contribute.

## License

MIT. See `LICENSE`.

# CLAUDE.md

## About This File
Agent guidance: decisions, conventions, and gotchas that can't be inferred
from reading code. Keep it minimal: every line competes for the agent's
attention and biases its behavior. Don't add file listings, tech stack
descriptions, or anything an agent discovers by exploring the source. When
updating, ask for each line: "would removing this cause an agent to make a
mistake?" If not, cut it.

## Project Overview
zpinit: single static Go binary that runs as PID 1 in ScaleCommerce's Docker
images. Replaces supervisord, tini, the per-image `docker-entrypoint.sh`,
and (in the Node clustering case) PM2. Linux-only in production: Pdeathsig
and /proc are load-bearing; macOS dev compiles via build tags but doesn't
exercise PID-1 paths. Phase-by-phase rationale lives in `git log`.

## Docs landscape
Read the matching doc before touching the topic; update it in the same
commit when the topic changes.

- `README.md`: three-modes overview, quickstart, operator-command summary.
- `docs/why.md`: motivation, design decisions, non-goals.
- `docs/configuration.md`: full TOML schema, `--check-config` rules,
  service-file conventions (dotfile/`.disabled` skip).
- `docs/clustering.md`: replicas, reusePort, PM2 comparison, migration.
- `docs/architecture.md`: packages, state machine, boot/reload/shutdown,
  reaping, in-place upgrade, control protocol (including the streaming
  extension).
- `docs/security.md`: threat model, control socket, log handling, env
  injection, parent-death signal, in-place upgrade.
- `docs/troubleshooting.md`: operator runbook, symptom-indexed. A new
  gotcha below with an operator-visible symptom gets an entry there in
  the same commit; this file is agent-facing, that one is not.
- `docs/development.md`: build/test/lint commands and platform notes.

## Load-Bearing Design Rules

**CMD wins over services.** A non-empty CMD (after `flag.Args()`) makes
zpinit `syscall.Exec` it (fork and stay resident with `--init`, always
in machine mode) and ignore `services/`. No CMD means supervise
mode, even with an empty `services/`: the control socket comes up and an
operator can add services via `zpctl reread` or SIGHUP. Same image yields
three modes from this rule: production (no CMD, supervise), debug
(`docker run image bash`, wrap), one-off task (`docker run image php cli`,
wrap). Never re-add a "supervise + main task" combined mode; express
foreground workers as a service with `restart = "never"` plus
`exit_code_from = "<worker>"`. Deliberately rejected during design.

**Reaping uses tini's pattern.** One `wait4(-1, WNOHANG)` site, in
`internal/reaper.Reap`, dispatched by PID. Never call `cmd.Wait()` per
service: it races the centralized reap loop and the kernel picks a winner,
losing the exit code. `SpawnTracked` holds its mutex across `cmd.Start()`
so the new PID is registered atomically, closing the spawn-then-track race
for fast-dying children.

**Control socket has two layered access gates.** Filesystem: bind runs
under `syscall.Umask(0o177)` so the socket is born `0600`. Without the
umask flip the socket is briefly `0755` and a non-root local process
wins a TOCTOU race. No chmod after the bind (`os.Chmod` follows
symlinks). Umask is process-global, so `ControlServer.Bind` runs
synchronously in `main` BEFORE `orch.Run`: bound concurrently, a
service spawn inside the flip got an owner-only log directory or file.
Peer credentials: every accepted connection is gated by `SO_PEERCRED`
(`authorizePeer` in `peercred_linux.go`), rejected unless the peer UID
equals the daemon's effective UID. Linux only; the macOS dev stub
returns nil. If you loosen socket perms to allow non-root operators,
lift the peer-cred check rather than widen the socket mode.

**Machine mode is detected, never configured.** PID 1 in the kernel's
initial PID namespace (`machine.Detect`) is the only switch for
`reboot(2)`, the vsock exec listener and reading `machine.json`. Never
add a flag or env var for it: that is what keeps a container from ever
rebooting or opening a root exec listener reachable by a hypervisor.
In `main`, every way out goes through the `exit` closure (which calls
`machine.End`, never returning); a bare `os.Exit` or `return` on a
machine-reachable path panics the guest kernel.

**Stop signals come from the stop latch** (`cmd/zpinit/signals.go`),
installed at startup and shared by every phase; the sink catches the
rest. Don't add per-phase `signal.Notify` for TERM/INT/QUIT or a
`signal.Ignore` anywhere (SIG_IGN survives the wrap exec). USR1/USR2
are stop signals in machine mode only (busybox `halt`/`poweroff`); in a
container they must stay forwardable to an `--init` CMD.

**`execproto` and the reset line are published contracts.** Host-side
clients import `execproto` (the only package outside `internal/`) and
match `zpinit: reset ` on the serial port. Change either only
additively; an incompatible exec change bumps `execproto.Version`, an
incompatible reset line needs a new prefix. zpinit names no particular
host or bringup init: they depend on zpinit, never the reverse. `TestWireValuesPinned` and
`TestResetLineFitsHostBuffer` guard them: fix the code, not the test.

## Non-Goals (push back, don't code)
No log capture via pipes (FD inheritance only; pipes deadlock; so no
tee to file plus stdout either), no log rotation beyond copy-and-truncate
by size or interval with optional gzip (no calendar schedules, dated
names, or hooks), no service dependency
graphs (filename order + readiness probes only), no env interpolation in
configs, no web UI / XML-RPC / metrics endpoint, no Windows / FreeBSD
support, no interactive `zpctl fg`.

## Conventions
- **Docs sync.** Every user-visible behavior change updates the matching
  doc(s) in the same commit, plus a `CHANGELOG.md ## Unreleased` entry
  for anything a release note would mention. Stale docs are worse than
  missing ones; the release workflow ships whatever is on disk.
- **No em-dashes** in any writing (CLAUDE.md, code comments, CHANGELOG,
  docs). Use periods, colons, or semicolons.
- Tests use the standard library only. No testify, gomock, or similar.
- Only approved external dependency: `github.com/BurntSushi/toml`.
  Anything else needs explicit approval before `go get`.
- If a design decision is ambiguous, ask before coding. The architecture
  is the result of multi-round discussion; re-litigating without surfacing
  risks shipping a different product than intended.
- **Don't commit, push, or tag on your own.** When a change looks ready,
  summarize what's staged and ask. Operators often try things in a real
  Docker workload before a commit lands; tag pushes trigger a public
  release.
- GitHub Actions in both workflows are pinned to commit SHAs, never
  floating tags (the release pipeline has GHCR push rights). When
  upgrading, dereference the new tag with
  `gh api repos/<owner>/<repo>/commits/<tag> --jq .sha` (not
  `git/refs/tags/<tag>`: for an annotated tag that returns the tag
  object, not the commit)
  and put the human-readable version in the trailing comment.
  Dependabot (`.github/dependabot.yml`) opens those bumps itself and
  keeps the comment in sync; it holds every release back 7 days
  (`cooldown`) so a yanked or hotfixed release never reaches a PR.
  Don't shorten the cooldown without asking.

## CHANGELOG.md

The release workflow extracts the section whose heading is exactly the
tag (`## vX.Y.Z`, or `## vX.Y.Z ` followed by anything) verbatim into
the GitHub release body, up to the next `## `. A tag without such a
section fails the release in its first step, before the image is
pushed. So:

- New version sections go at the very top.
- Nothing outside the tag's section leaks into the release body.
- The `## Unreleased` heading is the accumulation target between
  releases; forgetting to rename it fails the release rather than
  publishing it.

Entries lead with a **bold headline** stating what changed (or broke,
for fixes) followed by 2-4 lines on *what it does now* and *why the
user cares*. No implementation details (file/lock/function names)
unless load-bearing for an operator. No marketing language, no "this
commit", no phase numbers.

**Not every change earns an entry.** The changelog is the operator's
release note, not a commit log: it answers "what changed for me?" Be
selective. When unsure, ask "would an operator running zpinit in
production want to know this before upgrading?" If not, it's quiet
cleanup and belongs in `git log` only.

- *Worth an entry:* new or changed config keys / CLI flags / zpctl
  verbs; changed default behavior; bug fixes an operator could have
  hit; anything that changes boot, reload, shutdown, or exit-code
  semantics; security-relevant changes; new supported platforms or
  runtimes.
- *Quiet cleanup (no entry):* internal refactors and dedup that leave
  behavior identical, test-only changes, comment/doc wording, CI and
  build-tooling tweaks, dependency bumps with no user-visible effect,
  performance work with no observable behavior change.

A batch of quiet cleanups does not accumulate into an entry; several
invisible refactors are still invisible. If a "cleanup" turns out to
change observable behavior, it was never quiet; give it an entry.

**Cutting a release** (when asked):

1. Confirm clean tree + CI green on `main`.
2. Rename `## Unreleased` to `## vX.Y.Z`. Bump choice: breaking
   change is major, new feature is minor, otherwise patch. Pre-1.0
   we may still bump minor for breaking changes; confirm if
   ambiguous.
3. Commit `release: vX.Y.Z`.
4. `git tag vX.Y.Z && git push origin main vX.Y.Z`. Tag push triggers
   the public release; never do this without an explicit go-ahead.

What the tag runs (`.github/workflows/release.yml`), in order: extract
the release notes (fails on a missing section); `go test -race`; build
zpinit and zpctl for linux amd64 and arm64; check the amd64 binaries
report the tag (an `-X main.version` path that matches no variable is
silently ignored by the linker); `checksums.txt`; push
`ghcr.io/0ploy/zpinit` as `X.Y.Z`, `X.Y` and `latest`; publish the
GitHub release. A failure after the image push leaves the image tags
published without a release: fix forward with a new patch tag rather
than moving a tag that is already pulled.

## Gotchas

- entrypoint.d waits on its scripts with `cmd.Wait`, so the SIGCHLD
  reaper loop (`startReapLoop`), and everything that spawns through
  the reaper (services, the `--init` CMD, vsock exec sessions), must
  start after entrypoint.d returns. A concurrent `wait4(-1)` steals
  the scripts' exit codes.

- A child that may carry `SysProcAttr.Credential` is started with
  `service.Start`, never `cmd.Start`. Go spawns vfork-style, so the
  child's uid switch runs in zpinit's address space and leaves PID 1
  non-dumpable (`/proc/1/environ` unreadable to container root, facter
  warns); `service.Start` restores the flag. Spawn and restore stay
  under one lock (`startMu`): a restore that lands while another child
  is switched but not yet exec'd makes that child, which still shares
  PID 1's memory, attachable by its own uid. Never restore the flag
  from anywhere else.

- `ZPINIT_ENV_FILE` is an internal/test override for the env-file path.
  Production always reads `/run/zpinit/env`. Don't expose it in
  `--help` or document it publicly. `ZPINIT_TEST_COVERDIR` is the
  same kind of thing for the integration harness (`make coverage`);
  it lives only in `test/integration` and `docs/development.md`.

- Runner tests: `handleStop` sets Stopping BEFORE it calls
  `SignalGroup`, so `waitState(StateStopping)` followed by a bare
  `signalsReceived()` is a race that `-count=3` reproduces. Use
  `waitSignals` from `fake_test.go`. `waitState` drains the observer
  channel when it short-cuts on `State() == want`; without the drain a
  stale event satisfies a later wait for the same state (Running ->
  Backoff -> Running returned before the respawn, CI-only flake).
  Keep the drain. Integration tests: without a
  `[ready]` probe a service counts as booted the moment it is spawned,
  so "exits immediately" is EXITED, not a boot failure; RUNNING means
  spawned, not that the child's first command has run, so poll for its
  side effect (`waitForFile`) instead of a single `Stat`; and filename
  order fixes spawn order only, so an ordering assertion needs a
  probe on the earlier service.

- Initial boot is fatal on failure unless the service opts out with
  `on_boot_failure = "continue"` (per-service, default `"fail"`). Only
  `Orchestrator.boot` consults it; reload-added services that fail to
  boot have never been able to abort the container. Keep the default
  fatal: an orchestrator needs a container that cannot start to say so,
  and only an operator who needs `docker exec` to survive a broken app
  (dev images) should trade that away.

- `boot_timeout` is per-service, both at initial boot and reload: each
  service gets its own fresh `context.WithTimeout`. A legitimately slow
  first service can't starve later services of their probe window.
  Don't refactor `boot` to share one ctx across services. Per-script
  timeouts cover entrypoint.d separately, so a slow `composer install`
  doesn't eat the service-boot budget.

- The `exit_code_from` watcher fires only on a terminal state the
  service reached ON ITS OWN (an exit under a non-restarting policy, or
  FATAL). Operator-driven terminal states never fire it: `RestartCtx`
  transits `Stopped` between its stop and start halves, so treating any
  `WaitTerminal` return as terminal made `zpctl restart <target>` shut
  the container down. `stoppedManually` is NOT usable for this
  (`handleStart` clears it the moment the restart's start half runs, so
  a watcher reading it after waking sees `false`); `setTerminal` latches
  the reason into `lastTerminal` before the transition instead, and the
  latch is never cleared by a later Start. The watcher LOOPS: on an
  operator edge it parks in `WaitLeftTerminal` and resumes watching, so
  a service restarted once can still end the container later. Don't
  collapse it back to a single `WaitTerminal` and don't switch the
  predicate to `CompletedCleanly` (that requires exit code 0, which
  would stop a failing `restart = "never"` worker from propagating its
  exit code, the whole point of the key).

- Production code calls `Runner.StartCtx`/`StopCtx`, never bare
  `Start`/`Stop`. The bare versions block forever if the Run goroutine
  has exited (`cmds` buffer accepts the send, but `<-done` never
  fires). Bare versions exist only for tests where Run is always alive.

- **Orchestrator lock discipline.** `o.runners`, `.cfg`, `.baseEnv`,
  `.runnerCtx`, `.wg`, `.earlyShutdownCh`, `.shutdownOnce`,
  `.watcherCancel`, `.watcherGen`, and `.stopping` are protected by
  `o.mu` (RWMutex). `o.reloadMu` serializes Reload-vs-Reload AND
  Reload-vs-watcher-driven autoscale: `OnResourceChange` holds it
  across the `SetResourceEnv → SetCurrentSnapshot → planAutoScale`
  triad so a SIGHUP racing with a watcher commit can't observe a
  half-updated `o.cfg` or overwrite the scaler's `Replicas.N` with a
  stale disk-loaded value. Only the planning is under the lock; the
  actual scale teardown/boot (`applyAutoScale`) runs OUTSIDE `reloadMu`
  because scale-down blocks on `stop_timeout` and would otherwise
  freeze every operator reload for that window. The split is safe
  because both directions RE-VALIDATE against the live
  `(o.cfg, o.runners)` pair instead of trusting the planned action:
  `scaleUp` re-acquires `reloadMu` for its (cheap, non-blocking)
  registration and re-reads spec/target/running via
  `currentAutoState`; `scaleDown` re-snapshots victims the same way.
  Don't revert to applying the planned `(spec, running, target)`
  verbatim: a Reload restarting the service between plan and apply
  would then register old-spec runners with duplicate replica
  indices, a state the `index >= target` victim selection can never
  undo. `scaleUp` allocates the smallest FREE indices (a partial
  scale-down failure leaves holes; `len(running)`-based allocation
  mints a still-live index). `Reload` also never diffs an auto
  service's replica count (`servicesEqual` ignores auto `N`; the
  scaler owns it).
  The fanout reload runs outside `reloadMu` because per-runner reloads
  only touch that runner's state. External
  readers must use `snapshotRunners()`; iterating the live slice while
  Reload mutates it is a data race confirmed by `go test -race`.

- **Shutdown latch.** `stopAll` sets `o.stopping` (under `o.mu`, in
  the same critical section as its teardown snapshot) and the next
  `Run` resets it. Every path that can register or start a runner
  checks it: `Reload`/`ReloadScoped` at entry, `registerAndBoot`
  under the registration lock, `runReloadBoots` per job, the control
  `start`/`restart` verbs, and `OnResourceChange`. A runner
  registered after stopAll's snapshot is never stopped gracefully
  (Pdeathsig SIGKILL at PID-1 exit), so refusal is the only safe
  answer. `OnResourceChange` must do its `wg.Add` inside the same
  `o.mu` section as the stopping check: an unlocked Add can race
  Run's deferred `wg.Wait` at zero counter, which panics.
  Entry checks alone are not enough: a `zpctl restart` (or reload
  fanout) already in its stop half when stopAll begins wakes on the
  same Stopped edge and calls Start. So stopAll also latches every
  snapshotted runner (`setShuttingDown`, same critical section) and
  `handleStart` refuses with `errShuttingDown`; `Run` clears it.
  `stopRunnerGroup` deliberately does NOT skip Pending runners: a
  queued `cmdStart` (cmds is buffered) can still spawn one, and the
  FIFO queued stop is what tears that child down again.

- Boot paths that need a runner's current baseEnv (readiness probe env
  in `bootOne` / `bootReloadJob`) MUST go through `r.BaseEnv()`, not a
  bare `r.baseEnv` read. `Runner.SetBaseEnv` fires from
  `SetResourceEnv` while initial boot or reload-boot is still running,
  so the bare read races the slice header.

- `Reload` registers added/restart-new runners synchronously but boots
  them in a single detached goroutine (`runReloadBoots`), one at a time
  in filename order. Don't make boot synchronous (sum of boot_timeouts
  blew past any reasonable client deadline) and don't fan out one boot
  goroutine per service (loses the readiness-blocks-next-service
  property that initial boot relies on). Boots use `o.runnerCtx`, not
  the reload caller's ctx, so they survive client disconnect.
  `runReloadBoots` holds `o.reloadBootMu` for its loop so back-to-back
  reloads serialize their boot phases; `reloadBootMu` is separate from
  `reloadMu` so the diff phase of reload N+1 isn't blocked by the boot
  phase of N (which can run for many seconds).

- `Reload` propagates `globals.Env` changes by restarting every
  reloadable service (children can't be re-env'd in place). main.go
  installs `SetBaseEnvBuilder` to recompose baseEnv from new globals +
  boot-time `containerEnv` + boot-time `scriptEnv` (entrypoint.d delta
  captured in `run`). Without a builder, `Reload` leaves `baseEnv`
  unchanged (the test default).

- `removeServiceGroup` only deregisters runners after `WaitTerminal`
  succeeds. On stop failure it leaves the runner registered so its Run
  goroutine keeps tracking the still-live child; the next reload diff
  retries. Dropping a runner with a live child would leak an unmanaged
  process under PID 1 with no zpctl handle. `runCancel` is called only
  on successful removal so the Run loop stays alive while the child
  is. It also latches the runner (`markRemoving`) before stopping it;
  `handleStart` refuses latched runners with `errBeingRemoved`. That
  closes the other door to the same leak: a queued `zpctl start`
  respawning the child between WaitTerminal success and
  deregistration. Cleared on stop failure so the retained runner
  stays operable for the retry.

- A service file that fails to parse or validate is skipped into
  `cfg.SkippedFiles`, never fatal to the batch: the other valid files
  still load. `computeDiffLocked` excludes skipped filenames from the
  remove set, so a reload over a now-broken file leaves the running
  service untouched instead of tearing it down. Don't let a skipped
  file fall through to removal, and don't make per-file parse/validate
  errors abort `Load` (only dir-level problems and cross-service
  conflicts like name collisions / `exit_code_from` are fatal).

- `stopAll` schedules teardown per filename group: reverse filename
  order BETWEEN groups (filename encodes dependency order so dependents
  drain through their dependencies before SIGTERM), parallel WITHIN a
  group (all replicas share a logical service and have no inter-replica
  flush ordering). `removeServiceGroup` reuses the same shape on the
  reload path. The control-socket verbs `start` / `stop` / `restart`
  follow it too, so `zpctl restart all` on `replicas = 64` finishes in
  one stop_timeout instead of 64.

- Shutdown wait budget is recomputed at signal time via
  `Orchestrator.ShutdownBudget()`, never snapshotted at boot. Counts
  one `(stop_timeout + reapGrace)` per filename group, not per runner.
  Reload can add services or bump `stop_timeout` after launch; the
  supervisor outer wait must cover stopAll's inner wait, otherwise the
  runtime hard-kills PID 1 mid-graceful-shutdown.

- Service log files (`log.stdout`/`log.stderr`), `cmdTail` reads, and
  `cmdTailFollow` reopens (on rotation) all open with `O_NOFOLLOW`. A
  symlink at the leaf is rejected; `readLastBytes` and the follow loop
  also require `Mode().IsRegular()`. The parent directory is auto-
  created with `MkdirAll` mode 0755 just before the open, so operators
  don't need a per-image `entrypoint.d/00-mklogdir.sh`. Only operator-
  named paths are ever mkdir'd; the leaf check is unaffected.

- Log rotation (`internal/logrotate`) is copy-then-truncate and must
  stay that way: the child holds the inherited `O_APPEND` descriptor,
  so a rename-and-recreate rotation leaves it writing to the renamed
  file forever. `O_APPEND` is also what makes the truncate safe (a
  plain descriptor would keep its offset and leave a sparse hole).
  The loop takes its file list from `Orchestrator.LogTargets()` on
  every tick rather than caching it, so reload-added services and
  scaled replicas are covered. Compression runs after the truncate,
  never before: gzip is slow and would stretch the time the live file
  sits over its limit. `stderr = "stdout"` is a keyword that
  reaches `service.Spawn` unresolved (it must also work for
  `inherit`); anything that treats `[log]` values as paths goes
  through `config.IsLogFile`.

- Wire-protocol responses sanitize every line via `sanitizeLine`:
  CR/LF become spaces and a lone `.` is prefixed with a space. The
  one-shot path (`WriteResponse`) and the streaming helpers
  (`WriteStatusLine` / `WriteBodyLine` / `WriteEnd`, used by
  `tail --follow`) share the same sanitizer. Don't add a streaming
  write path that bypasses it: log content and TOML errors can carry
  CR/LF, and a tainted line would otherwise split fields across
  frames or end the body early at the client.

- Streaming-verb dispatch (`isStreamingRequest` → `handleStream`) runs
  the handler with the read deadline cleared and a per-drain write
  deadline. `handleStream` writes the response terminator after the
  handler returns; handlers must NEVER write the terminator
  themselves. New streaming verbs add to `isStreamingRequest`, write
  a status line, stream body lines via `pc.WriteBodyLine`, return.

- `replicas = N` expands one service spec into N first-class Runners
  with the same `cfg.Filename` but distinct `replicaIndex`. The diff
  key stays at the filename level. Service-spec comparison uses
  `r.Spec()` (the unmodified spec), not `r.Cfg()`, because the
  per-replica `Log.Stdout` rewrite (`{index}` expansion) would
  otherwise show as a phantom diff every reload. Use
  `NewRunnerForReplica(cfg, spec, ...)` (via `expandServiceToRunners`
  or `scaleUp`) to construct per-replica runners; never set `r.spec`
  by hand.

- Replica log paths default to a shared file across all N replicas.
  `replicaLogPath` only rewrites when the spec contains `{index}`.
  Linux `O_APPEND` is atomic below `PIPE_BUF` (typically 4096 bytes),
  so concurrent appends from N replicas don't tear line-sized log
  output. Operators wanting per-replica files opt in via `{index}`.
  Auto services are ALWAYS treated as replicated (index env +
  `{index}` expansion), even at a resolved target of 1: replica 0
  must look the same before and after a 1-to-4 scale-up. Only static
  `replicas = 1` keeps the pre-replica env/log footprint.

- `findRunnerLocked(name)` matches by `cfg.Name` only and returns the
  first replica for replicated services. Control verbs use
  `resolveTarget(snap, arg)` which parses `svc/N`. `exit_code_from` is
  rejected at config-load for replicated/auto services so its
  `findRunnerLocked` call site stays unambiguous.

- The `exit_code_from` watcher uses a per-installation generation
  counter (`watcherGen`). Each `installExitCodeWatcher` bumps it; the
  spawned goroutine captures it and re-checks under `o.mu.RLock`
  before `once.Do(close(earlyCh))`. Cancel of `wctx` doesn't
  synchronize with goroutine progress, so the gen check is required:
  a retarget racing with the old target reaching terminal state would
  otherwise shut the supervisor down for a service the new config no
  longer cares about.

- Bounded post-SIGKILL reap waits in `entrypoint.runOne` and
  `probe.defaultProber` (constants `scriptReapGiveUp` /
  `probeReapGiveUp`, both 5s). A child pinned in uninterruptible
  kernel sleep (D state) can't be SIGKILL'd until its syscall
  completes. The cap=1 buffered channel each helper waits on absorbs
  the eventual reap send, so abandoning is safe (one leaked goroutine,
  no memory growth).

- Backoff carries per-replica deterministic ±10% jitter seeded with
  `replicaIndex`. `r.jitterRand == nil` disables it (the
  `backoffStep` path skips the shift). Unit tests that assert exact
  Advance(delay) timings must clear `r.jitterRand` after `NewRunner`;
  the existing runner-test fixture does this.

- The resource watcher is gated on `Config.NeedsResourceWatch()`
  (any `replicas = "auto"` or non-empty `reload_on_change`), because
  those are its ONLY two consumers; without one, a committed `Change`
  has nowhere to go and the poll loop is pure cost on a host running
  many containers. `Orchestrator.SetConfigCommitHook` re-runs the
  predicate after every committed reload (fired from `applyReloadDiff`,
  the single commit point shared by `Reload` and `ReloadScoped`) so a
  newly-added auto service still arms it. The lazy start is
  deliberately ONE-WAY: `Watcher.Start` is one-shot (`w.started`), so
  stopping and restarting would mean building a fresh Watcher and
  re-subscribing, and the reward is only reaching the pre-gate status
  quo. Don't add a stop path. Consequence to keep in mind when
  touching env: with the watcher off, the `ZPINIT_CPU_*` /
  `ZPINIT_MEMORY_BYTES` values are fixed at boot-time detection, so
  `OnResourceChange`'s baseEnv recompose never runs.

- The watcher and the orchestrator each hold a snapshot, and nothing
  but two rules keeps them equal. `Watcher.Start` takes the
  ORCHESTRATOR's snapshot as baseline (`orch.CurrentSnapshot()`) and
  observes once at loop start; never prime it from a fresh `Detect`,
  or a lazily started watcher adopts limits the orchestrator never
  saw and stays silent. And a `Change` received from the subscription
  is only a wake-up: `syncResources` (cmd/zpinit) re-reads
  `watcher.Current()` and computes the dimensions against what the
  orchestrator has applied, because the cap-1 channel drops commits
  made while `OnResourceChange` is blocked in a scale-down. Don't
  dispatch the received `Change` directly.

- `Snapshot.MemoryBytes == 0` means unlimited or undetected, so
  nothing may compute its way down to 0. `WithReserves` leaves a
  `reserve_memory` at or above the limit unapplied (callers warn via
  `ReserveExceedsMemory`); don't "fix" that into a floor.

- Detection resolves THIS process's cgroup from `/proc/self/cgroup` +
  `/proc/self/mountinfo` (`resolveCgroupLayout`); the cgroupfs mount
  root is NOT the container's cgroup under `--cgroupns=host`, with the
  host's `/sys/fs/cgroup` bind-mounted in, or under some k8s/LXC
  layouts, and reading it there reports the whole machine's budget.
  `ZPINIT_CGROUP_ROOT` short-circuits resolution and keeps the legacy
  shape (root is the unified dir, v1 controllers are subdirectories);
  every existing fixture depends on that. `Snapshot.CgroupResolved`
  false means "unverified", never "no limit": don't let a caller treat
  it as unlimited. Deliberately not cached, so a per-test
  `t.Setenv(ZPINIT_CGROUP_ROOT)` keeps working.

- The resource watcher waits on inotify (`internal/resources/
  notify_linux.go`); `[resources] poll_interval` (15m) is only a
  BACKSTOP for what inotify cannot see (a kernel-derived limit change
  such as a parent cpuset propagating into `cpuset.cpus.effective`, and
  sandbox runtimes that accept the watch but never deliver). Rules that
  are load-bearing: watch ONLY `IN_MODIFY`; `IN_ACCESS`/`IN_OPEN` fire
  on the `Detect` that a wake triggers, so the loop would drive itself;
  treat a wake as "re-Detect" and never as a per-dimension signal (the
  runtime writes `cpu.max` and `memory.max` non-atomically, so an event
  can land on a half-applied change); and call `rearm()` on EVERY
  observation rather than tracking watch state, because
  `inotify_add_watch` is idempotent and that is what self-heals a
  dropped watch after `IN_IGNORED` (cgroupfs remount) or a transient
  `ENOSPC` (per-UID watch budget exhausted by another process in the
  container). `cgroupLimitPaths` must list every file `readCgroupV2` /
  `readCgroupV1` / `readCPUSetCount` read, or a limit can move without
  waking anyone until the backstop.

- `Watcher.notifier` is a swappable field, not a constructor arg,
  because the watcher tests run inside a `testing/synctest` bubble: a
  goroutine parked on a real inotify read is not "durably blocked", so
  the bubble's virtual clock never advances with a live notifier. The
  bubbled tests set it to nil (`newBubbleWatcher`) and exercise the
  backstop path, which runs the same `observe()` body; the notifier
  itself is covered by `notify_linux_test.go`, which is `//go:build
  linux` and does NOT run on a macOS `make test`. See
  docs/development.md for how to run it in a container.

- **In-place upgrade** (`zpctl upgrade`: `cmd/zpinit/upgrade*.go`,
  `internal/supervisor/handover.go`, `internal/handover`). It execs a
  new binary over PID 1 with services running, so each rule below is
  what keeps a mistake from ending the container:
  - `planResume` is a pure function of the state's bytes: no disk, no
    kernel. The pre-flight check runs it in a child of the new binary
    and the takeover runs it again; a config read from disk there
    would make the check prove nothing. The config travels as TOML
    text (`config.Source`), never as structs.
  - A takeover has a point of no return: `startReapLoop` in
    `runSupervise`. Before it nothing may reap, signal or start a
    process (that is what lets `abortTakeover` exec the previous
    binary back). After it nothing may be fatal: no early return, and
    `Orchestrator.boot` never fails a resumed Run.
  - Before `runTakeover`, nothing in `main` may exit. The new image is
    exec'd with the OLD command line, so flags are parsed with
    `ContinueOnError` in a takeover and an error goes to
    `abortTakeover`. Flags are defined once (`defineFlags`) because
    the pre-flight check parses that command line too (`checkArgs`):
    a flag that is removed or renamed makes every instance started
    with it un-upgradable in place, so prefer keeping it as a no-op.
  - The control socket is handed over as a listening descriptor and
    adopted (`AdoptListener`), not bound again. The fallback bind sits
    where a boot's does: synchronously before `orch.Run`, because the
    bind flips the process umask. Never retry it from a goroutine.
  - Freeze order in the outgoing image: stop the reap loop, then park
    the runners (`FreezeRunners`), then `SetPaused`. A runner parked
    before the last reap misses an exit, and the export names a PID
    that is gone.
  - Work that an image swap would strand between two of its steps
    (a restart between its stop and its start, a queued boot) must be
    visible to `Quiesce`: hold `reloadMu`/`reloadBootMu`, or bracket
    it with `beginOp`/`enterOp`. A new control verb that changes state
    goes into `changesState`.
  - The handover descriptors are inheritable across exactly one
    `execve`: cleared of close-on-exec right before it, set again if
    it fails, set first thing in the incoming image. A leaked one
    reaches every service, and the state holds the environment.
  - zpinit as PID 1 arms no Pdeathsig (`armPdeathsig`). `execve` ends
    every thread but the caller's and the kernel fires the signal per
    spawning thread, so it would SIGKILL services across an upgrade.
    Don't re-add it; the kernel already ends the namespace with PID 1.
  - The state format changes additively; an incompatible change bumps
    `handover.Format`. `upgradeTestFault` is set by `-X` in the
    integration suite only: never give it a run-time switch.

- Listener replicas without app-level `SO_REUSEPORT` opt-in will
  EADDRINUSE on every replica except the first to win the bind race;
  the child crash-loops past `MaxConsecutiveCrashes` and goes FATAL.
  `zpinit --doctor` catches the common Node-version cause pre-boot;
  the config layer can't see what options the interpreter supports.

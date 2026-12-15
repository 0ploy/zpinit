# Development

## Build

```sh
make build       # static binaries to bin/zpinit and bin/zpctl
```

CGO is disabled and the build uses `-trimpath` plus `-s -w`, producing
a ~3 MB static binary. The version string is set from
`git describe --tags --always --dirty`.

Requires Go >= 1.27 (the `go` directive in `go.mod`). CI and the
release pipeline both install it via `setup-go` with
`go-version-file: go.mod`, so bumping that one line moves every build.
The runtime floor matters: zpinit relies on the Go 1.25+ container-
aware `GOMAXPROCS` (its own scheduler tracks the cgroup CPU quota
instead of the host core count), and the test suite uses
`testing/synctest` (1.25+) for deterministic virtual-time concurrency
tests.

## Test

```sh
make test             # fast dev loop: unit tests, cached (Linux + macOS)
make test-race        # unit tests as CI runs them: -race -shuffle=on -count=1
make integration      # full-binary integration tests (Linux only)
make integration-race # the CI variant of the above
make coverage         # merged unit + integration coverage -> cover/coverage.html
make lint             # gofmt -s, go vet (incl. integration tag), staticcheck
make vuln             # govulncheck against the module
make check            # everything CI gates on: lint vuln test-race integration-race
```

Tests use the standard library only. No testify, gomock, or similar.
The approved external dependencies are `github.com/BurntSushi/toml`
and, for the line editor of zpctl's prompt only, `golang.org/x/term`
(which brings `golang.org/x/sys`); zpinit itself does not import it.
Anything else needs explicit approval before `go get`. `staticcheck`
and `govulncheck` run through `go run pkg@version` (versions pinned in
the Makefile), which uses the module cache and never touches `go.mod`.

CI runs the same Makefile targets: `make lint` + `make vuln` (lint
job), `make test-race` on Linux and macOS (unit job), then
`make integration-race` and `make coverage` once unit passes. It
triggers on pull requests and on pushes to `main` or a release tag, so
a branch with an open PR gets one run per push, not two, plus a daily
scheduled run on `main` so `govulncheck` sees a CVE published between
pushes (GitHub suspends the schedule after 60 days without a commit).
`-race` exists because the v0.3.x review surfaced a
data-race class in the supervise / reload / autoscale fan-out;
`-shuffle=on` exists so a test that only passes in file order fails
loudly; `-count=1` keeps a flake from hiding behind a cached pass.
Coverage is reported (job summary + artifact), not gated: a threshold
would only invite padding tests.

Dependabot (`.github/dependabot.yml`) opens weekly PRs for the SHA-
pinned Actions, `go.mod`, and the release image's base digest. Every
release is held back 7 days (`cooldown`) before it is proposed, so a
release yanked or hotfixed within a week never lands here; security
updates skip the cooldown.

### Coverage

`make coverage` produces one merged figure: unit test binaries write
binary coverage data through `-test.gocoverdir`, and the integration
`TestMain` builds instrumented `zpinit` / `zpctl` binaries when
`ZPINIT_TEST_COVERDIR` is set, pointing their `GOCOVERDIR` at the same
directory. `go tool covdata` merges all of it. The per-package `go test
-cover` lines printed during the unit phase are unit-only and look
low for `cmd/zpinit` (it is exercised through the real binary); the
"per package" block at the end is the real number.

### Writing tests against the fake runner

Runner state changes are observable before the matching signal lands:
`handleStop` transitions to Stopping, then calls `SignalGroup`. A test
that has just seen a state and wants the signal must use
`waitSignals(t, p, n, timeout)` from `fake_test.go`, never read
`signalsReceived()` directly after `waitState`; the bare read passed
by luck and failed under `-count=3`.

`waitState` returns early when the runner is already in the wanted
state, and drains the observer channel when it does. Observer events
are buffered and never dropped, so without the drain the event for an
earlier visit to a state can satisfy a later wait for that same state
before the runner re-enters it. A test that waits for A, then B, then
A again (restart after exit) relies on this.

### Integration test conventions

- One supervisor per test, config in `t.TempDir()`, socket path set
  through `control_socket` in `zpinit.toml`. `startZpinit` /
  `zpctlRunner` / `waitForRunning` / `waitForStateRow` in
  `reload_test.go` and `lifecycle_test.go` are the shared helpers.
- Assert what the product contract promises, not what the scheduler
  usually does. Filename order fixes spawn order only; a test that
  needs "B runs after A is up" gives A a `[ready]` probe.
- Without a `[ready]` probe a service is booted the moment it is
  spawned, so an immediate exit is a normal EXITED, not a boot
  failure. Boot-failure tests give the service a probe that never
  passes and let the child die while it is polling.
- RUNNING likewise means spawned, not that the child's first command
  has executed. A test that waits for RUNNING and then checks a file
  the child writes polls for it (`waitForFile`); a single `os.Stat`
  right after `waitForRunning` is a race CI reproduces.
- A zpinit that a test must observe exiting goes through `watchExit`;
  a bare `exited <- zp.Wait()` channel read twice (test body, then
  cleanup) hangs the suite until the `go test` timeout.

## Linux-only paths

zpinit uses `Pdeathsig`, `Setpgid`, and `/proc` in its hot paths.
macOS builds compile via build tags but don't exercise PID-1 paths.
Run `make integration` on a Linux box (or in a container) to validate
those code paths.

The resource watcher's inotify trigger (`internal/resources/
notify_linux.go`) is one of these: off Linux `newCgroupNotify` returns
nil and the watcher falls back to its backstop poll, so
`notify_linux_test.go` is `//go:build linux` and never runs on a macOS
`make test`. The same holds for machine mode's teardown
(`internal/machine/end_linux_test.go`) and the whole vsock exec server
(`internal/vsockexec/server_linux_test.go`; off Linux the server is a
stub). To exercise one without a Linux box:

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go test -c -o /tmp/res.test ./internal/resources
docker run --rm -v /tmp/res.test:/t:ro alpine:3.20 /t -test.v
```

The `-race` build needs cgo, so for a race-checked Linux run mount the
tree into a Go image instead:

```sh
docker run --rm --init -v "$PWD":/src -w /src golang:1.27 go test -race ./...
```

`--init` matters: without it `go` is the container's PID 1 and reaps
nothing, so a test that checks a killed grandchild is gone
(`TestExecConnectionDropKillsGroup`) finds its zombie and fails.

## In-place upgrade tests

`test/integration/upgrade_test.go` drives `zpctl upgrade` end to end.
An upgrade needs two binaries that differ, and the rollback needs a
"new" binary that passes the pre-flight check and then fails to take
over. `upgradeBin` builds those variants on demand with
`-X main.version=...` and `-X main.upgradeTestFault=...`. The fault
variable exists only for this: it is empty in every real build and
there is no way to set it at run time.

Most of the tests run zpinit as an ordinary process, where services
carry the parent-death signal, so their service files set `pdeathsig =
false`. `TestUpgradeAsPID1` covers what only PID 1 shows (no opt-out,
the process name after the switch, `docker stop` afterwards) in a
throwaway container, and skips without a docker daemon like the other
PID 1 tests. It copies its files in with `docker cp` rather than
bind-mounting them, so it also runs from inside a container that has
the docker socket and CLI mounted:

```sh
docker run --rm --init -v "$PWD":/src -w /src \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /path/to/static/docker:/usr/local/bin/docker:ro \
  golang:1.27 go test -tags=integration ./test/integration/ -run TestUpgradeAsPID1
```

## Linux dev environment (zdev)

`.zdev/config.yaml` defines one service, `app`: the `golang:1.27`
image with the repo synced to `/src` and the module and build caches
in named volumes. It runs no server; its value is that it IS Linux, so
`make integration` and the `//go:build linux` tests run there
directly, with `-race`, the same way CI runs them.

```sh
zdev start                    # container + file sync
zdev exec app make test-race  # any make target, from the Mac
zdev agent setup              # once: Claude Code for the image, login, token
zdev claude                   # Claude Code in a sandbox of the app image
```

Neither the service nor the agent sandbox has a docker daemon, so the
tests that run zpinit as a real PID 1 in a container
(`TestPID1InContainer`, and `TestContainerModeAsPID1` /
`TestContainerModeSupervisePID1SurvivesSignals` in `init_test.go`)
skip there and run on the ubuntu CI runner. Per-developer overrides go
in `.zdev/local/config.yaml` (gitignored).

## Project notes for agents

`CLAUDE.md` in the repo root documents the load-bearing design rules
and gotchas that don't fall out of reading the source. Update it when
a non-obvious invariant changes; keep it short.

## Implementation history

The implementation history is in `git log --oneline`. Each phase is
one commit with a detailed message explaining what landed and why.
Per-phase rationale lives in commit history; the docs cover stable
state.

# Security

zpinit runs as PID 1 in a container. This document describes the
security properties it tries to maintain, and the ones it deliberately
does not.

## Threat model

zpinit assumes a single trusted operator (root inside the container)
and possibly less-trusted child services running as other UIDs. The
goals are:

- A non-root process inside the container cannot impersonate the
  operator over the control socket.
- A misbehaving or hostile service config cannot trick zpinit into
  writing into operator-only files (e.g. `/etc/shadow`).
- A service writing crafted log lines cannot corrupt the wire protocol
  back to `zpctl`.

zpinit is **not** a sandbox. It does not isolate services from each
other beyond what the kernel already does for separate UIDs. Container
escape, kernel exploits, and host-level threats are out of scope.

## Control socket

`/run/zpinit.sock` is the only IPC surface, and it has two independent
access gates:

1. **Filesystem permissions.** The socket is bound under
   `syscall.Umask(0o177)` so it is born `0600`. Without the umask flip
   there is a brief window where the socket is `0755` and a non-root
   local process can win a TOCTOU race. No chmod follows the bind:
   `chmod(2)` follows symlinks, so it would act on whatever the path
   points to by then.
2. **Peer credentials.** Every accepted connection is gated by
   `SO_PEERCRED` (Linux). The peer's effective UID must match the
   daemon's effective UID; otherwise the connection is dropped before
   any command is read. macOS dev builds skip this check (they only
   exist for compile-testing, not production).

These gates are layered, not redundant. If you ever loosen the
filesystem permissions to allow a non-root operator UID, you must keep
the peer-cred check, not widen it. Non-root services in the same
container cannot use `zpctl`.

The client resolves the socket path from `--socket PATH`, then the
`ZPINIT_SOCKET` environment variable, then `/run/zpinit.sock`. This only
changes which socket `zpctl` dials; it does not relax either access
gate. The daemon binds the path from `control_socket` in
`zpinit.toml`, so a non-default socket must be configured on both
ends.

Keep the socket in a directory only the daemon's user can write to
(the default `/run` is). zpinit removes a stale socket at the path
before binding, and whoever can write to the directory can remove or
replace the socket and the `<control_socket>.lock` file next to it, so
a world-writable location such as `/tmp` lets any local user cut
`zpctl` off. For the same reason, do not point two containers at one
socket path on a shared volume: the second supervisor refuses to start
while the first holds the lock.

## Log file handling

Service log destinations (`log.stdout`, `log.stderr`), `zpctl tail`
one-shot reads, and `zpctl tail --follow` streaming reads all open
the configured log path with `O_NOFOLLOW`. A symlink at the leaf of
a configured path is rejected at open time; the follow loop's
inode-comparison rotation detection cannot bypass this because every
reopen goes through the same `O_NOFOLLOW` path. `readLastBytes` and
the follow loop additionally require `Mode().IsRegular()`.

Rotation follows the same rule: both the read handle it copies from
and the write handle it truncates through are opened with
`O_NOFOLLOW`, and the truncate only happens if that handle is still
the file that was copied. Backups are created with `O_EXCL`, so a
file planted at `<path>.1` is never written through. The same holds
for the temporary file `compress` writes (`<path>.1.gz.tmp`): it is
created with `O_EXCL` and its timestamps are set through the open
descriptor, so neither a hard link planted at that name nor a symlink
swapped in while gzip runs redirects a write or a timestamp change.

Without this hardening, an operator typo or a hostile service config
could plant a symlink at a log path and cause zpinit to append a
child's stdout into a sensitive file. Symlinked parent directories
still resolve normally; only the leaf is gated.

## Wire-protocol sanitization

`zpctl tail` and `zpctl tail --follow` surface service-controlled
log content; config-error responses can contain multi-line TOML
messages. All flow through `ctlproto.WriteResponse` (one-shot) or
`ctlproto.WriteBodyLine` (streaming), which sanitize every line
identically: CR and LF become spaces, and a lone `.` is prefixed
with a space (the line-based protocol uses `.` as a body
terminator).

`zpctl cat` returns service files verbatim through the same path,
including any `[env]` values in them. That discloses nothing new: the
socket only accepts peers running as the daemon's UID, which can read
the files directly.

Without this, a service that writes a crafted log line could split a
single field across frames or end the response body early at the
client. The streaming path inherits the same guarantee because it
shares the sanitizer with the one-shot path.

## Env injection and `/proc`

Environment variables set via `[env]` in `zpinit.toml` (or written to
`/run/zpinit/env` by an entrypoint script) are exposed to the wrapped
CMD or to managed services through the standard Linux exec path. Once
a process is running with those variables in its environment, they are
readable via `/proc/<pid>/environ` by **any process running as the same
UID** (and by root).

This is a property of the Linux process model, not a zpinit-specific
weakness. Implications:

- `zpinit --plan` prints every `[env]` value in clear text. Running
  it in CI puts whatever is in `[env]` into the job log.
- Do not put secrets in `[env]` if other processes inside the
  container, running under the same UID, should not see them. A second
  service in the same TOML, or a `docker exec` shell as the same user,
  can read the environ file directly.
- Different UIDs are protected: `/proc/<pid>/environ` is `0400` owned
  by the process's UID, so a service running as `app:app` cannot read
  the environ of a service running as `db:db`.
- For real secrets, prefer mounted files with restrictive permissions
  (e.g. a Kubernetes secret mounted as `0400` and owned by the
  consuming service's UID), not env vars.

zpinit does not try to scrub `/proc/<pid>/environ`; doing so is not
possible from userspace once the process has started. The mitigation
is operator hygiene, not runtime enforcement.

PID 1 is no exception: zpinit's own `/proc/1/environ` and `/proc/1/exe`
are readable by root in the container. Starting a child under another
identity (a service's `user` / `group`) has the side effect of marking
zpinit non-dumpable, because the child switches identity in zpinit's
address space before its exec; that would leave those files readable
only with `CAP_SYS_PTRACE`, which root in a container does not have by
default. zpinit undoes it after each such start. Left alone it would be
no protection worth having: it would depend on whether some service
happens to set `user`, and every child's environ stays readable either
way. A zpinit the kernel itself started non-dumpable (a binary root
cannot read, `fs.suid_dumpable`) is not touched.

## Parent-death signal and `pdeathsig = false`

Nothing should keep running without a supervisor. How that is ensured
depends on where zpinit runs.

**As PID 1** (a container, a microVM) the kernel does it: when PID 1
of a PID namespace dies, every process in the namespace is killed, the
ones that double-forked away included. zpinit sets no parent-death
signal there, and `pdeathsig` in a service file has no effect. The
per-child signal would add nothing to what the kernel already does,
and it would break the [in-place
upgrade](architecture.md#in-place-upgrade): the kernel ties it to the
thread that started the child, and the `execve` an upgrade performs
ends every thread of zpinit but one, so services would be killed by an
upgrade that zpinit itself survives.

**Not as PID 1** (zpinit started by another init, on a host) there is
no such backstop, so every supervised child gets `Pdeathsig: SIGKILL`:
if zpinit dies, the kernel kills its children. A service can opt out
with `pdeathsig = false`. Such a service **outlives its supervisor**:
after a zpinit crash or restart it keeps running with no zpinit
tracking it, and a restarted zpinit starts a second copy unless the
service itself guards against that (a pidfile, a lock). The opt-out
exists for a host-side zpinit supervising long-lived per-VM shims that
must survive zpinit being replaced. `zpctl upgrade` needs it there:
it refuses to upgrade over a service that still carries the signal,
because the upgrade would kill it.

## In-place upgrade

`zpctl upgrade` makes PID 1 `execve` a binary named by a path, so it
is as privileged as an operation on the control socket gets. It adds
no new way in: the request comes over the control socket, with its two
gates (above), and whoever passes them can already stop every service
or end the container.

zpinit does not download the binary and does not verify where it came
from. That is the job of whatever put it on disk: a config management
tool comparing a pinned checksum, or the image build. What zpinit
checks is whether the file is a zpinit that can take over (it runs it
with `--upgrade-check` before switching), and that the file it
switches to is the file it checked.

The state handed to the next image contains zpinit's environment,
secrets included. It lives in an anonymous in-memory file (`memfd`; an
already-unlinked temporary file where that is unavailable) that never
has a name on disk. Its descriptor and the others that cross the
`execve` are inheritable for that one call only: the incoming image
marks them close-on-exec before it can start a child and closes the
state once it has taken over, so no service ever inherits them.

## Machine mode

As the kernel's init (see [machine-mode.md](machine-mode.md)) zpinit
gains three powers a container must never have: `reboot(2)`, a vsock
listener that runs commands as root, and acting on
`/run/zpinit/machine.json`. All three are gated on detection alone
(PID 1 in the kernel's initial PID namespace), never on a flag or an
environment variable, so a container cannot switch them on by mistake.
A container cannot change its PID namespace link; faking it by
mounting over its own `/proc` only fools that container's own zpinit,
which still is not the kernel's init and gets `EPERM`/`EINVAL` from
`reboot`. A fooled zpinit would also open the vsock exec listener if a
planted `machine.json` has an `exec` block, which is why the fake needs
control of the container's own `/proc` and PID 1 to begin with: it buys
nothing that container did not already have, except reachability from
a hypervisor when the host is itself a VM.

- **`machine.json` in a container** is reported with a warning and
  never read. In machine mode it is decoded strictly; a file that fails
  validation parks the machine and opens no exec listener.
- **vsock exec** accepts only peer CID 2 (the host). vsock has no peer
  credentials, so this is the whole authentication; a local process
  connecting over vsock loopback (CID 1) is refused. It is opened only
  with an `exec` block in `machine.json`, a double gate because vsock is
  not network-namespaced: in a container on a host that is itself a VM,
  a listener would be reachable from that VM's hypervisor.
- **The reset line is forgeable** by anything that can write the
  console. That is acceptable only because it carries nothing the host
  acts on more strongly than "the guest wants to end", which the guest
  can always achieve by exiting.
- An exec session's whole session (every process group in it) is
  killed when its connection drops, also while the exec is not reading
  stdin. A process that leaves the session with its own `setsid`
  survives until the machine ends, as a daemonised process would under
  `docker exec`.
- An exec is logged with its command (`argv[0]`) and the number of
  arguments, never the arguments themselves: they are the operator's
  (`sh -c 'mysql -p…'`), and the log goes to the console, which the
  host keeps on disk.
- The reset line is written only to a character device, so a
  `console` that names a disk cannot overwrite it.

## Non-goals

zpinit does not provide:

- Per-service filesystem isolation, namespaces, or seccomp policies.
  Use the container runtime for that.
- Encryption or authentication on the control socket beyond
  `SO_PEERCRED`. The socket is never exposed over the network.
- Audit logging of operator commands.
- Integrity verification of the binary or its config files. Use image
  signing and read-only root filesystems if you need this.

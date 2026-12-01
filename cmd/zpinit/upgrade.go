package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/ctlproto"
	"github.com/0ploy/zpinit/internal/handover"
	"github.com/0ploy/zpinit/internal/reaper"
	"github.com/0ploy/zpinit/internal/supervisor"
)

// In-place upgrade (`zpctl upgrade`): a running zpinit replaces itself
// with the binary on disk by execve. The process stays, and with it the
// PID and every child, so the services keep running; only the program
// supervising them changes. See docs/architecture.md, "In-place
// upgrade", for the whole sequence and what each step protects against.
//
// The outgoing side lives in upgrade_linux.go (upgrader.run), the
// incoming side in runTakeover. This file holds what both sides and the
// pre-flight check share.

// upgradeCheckToken starts the line a zpinit prints on stdout when it
// has read an upgrade state and could take over from it. The outgoing
// image insists on it: an exit status of 0 alone would also come from
// /bin/true, and exec'ing that as PID 1 ends the container.
const upgradeCheckToken = "zpinit-upgrade-check ok"

// upgradeTestFault makes a takeover fail on purpose. Only the
// integration suite sets it, at link time (-X main.upgradeTestFault=),
// to build the "new binary that passes the pre-flight check and then
// cannot take over" that the rollback exists for. Empty in every real
// build; there is no way to set it at run time.
//
//	takeover-error   the takeover fails (unless it is a rollback)
//	takeover-panic   the takeover panics (unless it is a rollback)
//	rollback-error   the takeover fails when it IS a rollback
//	drop-flag        this build has no --skip-entrypoint flag, like a
//	                 later release that retired one
//	state-no-args    the outgoing image leaves its command line out of
//	                 the state, so the pre-flight check cannot look at it
var upgradeTestFault string

// resumePlan is an upgrade state resolved against this build: the state
// itself and the configuration its text parses to here.
type resumePlan struct {
	state *handover.State
	cfg   *config.Config
}

// planResume turns the bytes of an upgrade state into a plan, or says
// why this build cannot take over from them. It is a pure function of
// its input: it reads no file and asks the kernel nothing. That is what
// makes the pre-flight check meaningful. The outgoing image runs this
// same function, on these same bytes, in a throwaway child of the new
// binary (runUpgradeCheck); whatever it would refuse at the real
// takeover it refuses there, where a refusal costs nothing.
func planResume(blob []byte) (*resumePlan, error) {
	st, err := handover.Unmarshal(blob)
	if err != nil {
		return nil, err
	}
	if st.ConfigDir == "" {
		return nil, fmt.Errorf("upgrade state names no config directory")
	}
	// The takeover is exec'd with this command line. A build that has
	// dropped or renamed one of its flags must be turned down here: at
	// the takeover it could only roll back.
	if err := checkArgs(st.Args); err != nil {
		return nil, fmt.Errorf("this version does not accept the command line zpinit is running with (%s): %w",
			strings.Join(st.Args, " "), err)
	}
	cfg, err := config.LoadSource(st.ConfigDir, &st.Config)
	if err != nil {
		return nil, fmt.Errorf("this version does not accept the running configuration: %w", err)
	}
	// Bind where the previous image was bound, not where the text says:
	// the two differ after an unapplied control_socket edit, and zpctl
	// is looking at the former.
	if st.ControlSocket != "" {
		cfg.Globals.ControlSocket = st.ControlSocket
	}

	// Every handed-over instance needs a service to belong to. A file
	// this version rejects (a key it dropped, a stricter check) would
	// leave its instances running with nobody supervising them.
	loads := map[string]bool{}
	for _, s := range cfg.Services {
		loads[s.Filename] = true
	}
	skipped := map[string]error{}
	for _, fe := range cfg.SkippedFiles {
		skipped[fe.File] = fe.Err
	}
	for _, r := range st.Runners {
		if loads[r.File] {
			continue
		}
		if err := skipped[r.File]; err != nil {
			return nil, fmt.Errorf("this version does not accept %s, which %s is running from: %w", r.File, r.Name, err)
		}
		return nil, fmt.Errorf("upgrade state has no service file %s for %s", r.File, r.Name)
	}
	return &resumePlan{state: st, cfg: cfg}, nil
}

// runUpgradeCheck is `zpinit --upgrade-check`: the pre-flight check a
// running zpinit makes of the binary it is about to become. The upgrade
// state arrives on stdin.
func runUpgradeCheck() int {
	blob, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<20))
	if err != nil {
		fmt.Fprintln(os.Stderr, "zpinit: read upgrade state:", err)
		return 1
	}
	if _, err := planResume(blob); err != nil {
		fmt.Fprintln(os.Stderr, "zpinit:", err)
		return 1
	}
	fmt.Printf("%s format=%d version=%s\n", upgradeCheckToken, handover.Format, version)
	return 0
}

// checkAnswerOK reports whether out, the stdout of an --upgrade-check
// run, is the answer of a zpinit that reads this build's state format.
func checkAnswerOK(out string) bool {
	line, _, _ := strings.Cut(out, "\n")
	return strings.HasPrefix(line, fmt.Sprintf("%s format=%d ", upgradeCheckToken, handover.Format))
}

// resumeInfo is what a takeover hands runSupervise in place of a boot.
type resumeInfo struct {
	state *handover.State
	fds   handover.FDs
	// procs are the adopted children, registered with the reaper before
	// the reap loop exists.
	procs map[supervisor.InstanceKey]supervisor.Process
	// rolledBack is why the image that was upgraded to gave up, when
	// this is the previous image exec'd back; empty on a real upgrade.
	rolledBack string
}

// upgradeCall is one `zpctl upgrade` on its way from the control
// handler to the supervise loop, which is the only place an upgrade
// runs: there it cannot overlap a SIGHUP reload or the start of a
// shutdown.
type upgradeCall struct {
	ctx  context.Context
	req  supervisor.UpgradeRequest
	done chan *ctlproto.Response
}

// upgrader is the outgoing side: what runSupervise knows that an
// upgrade needs.
type upgrader struct {
	log    *slog.Logger
	orch   *supervisor.Orchestrator
	reaper *reaper.Reaper
	latch  *stopLatch
	// machine is true in machine mode, where upgrades are refused.
	machine bool

	configDir string
	// socket is where the control socket is bound.
	socket       string
	containerEnv map[string]string
	scriptEnv    map[string]string

	// listenerFile returns a duplicate of the listening control socket
	// for the next image to adopt.
	listenerFile func() (*os.File, error)

	// pauseReap stops the SIGCHLD reap loop after a final drain;
	// resumeReap starts a new one.
	pauseReap  func()
	resumeReap func()
}

// upgradeRefused builds the response for an upgrade that will not
// happen and logs it: the container log should show a refused upgrade
// even when nobody kept zpctl's output.
func (u *upgrader) refused(format string, a ...any) *ctlproto.Response {
	msg := fmt.Sprintf(format, a...)
	u.log.Warn("upgrade refused", "reason", msg)
	return &ctlproto.Response{Code: ctlproto.CodeFailed, Msg: "upgrade refused: " + msg}
}

// upgradeEnviron returns env with the handover variables set for the
// next image: the descriptors, and the rollback reason if there is one.
// Any stale copies are dropped first.
func upgradeEnviron(env []string, fds handover.FDs, rollbackReason string) []string {
	out := make([]string, 0, len(env)+2)
	for _, e := range env {
		if strings.HasPrefix(e, handover.EnvFDs+"=") || strings.HasPrefix(e, handover.EnvRollback+"=") {
			continue
		}
		out = append(out, e)
	}
	out = append(out, handover.EnvFDs+"="+fds.Env())
	if rollbackReason != "" {
		out = append(out, handover.EnvRollback+"="+oneLine(rollbackReason, 500))
	}
	return out
}

// oneLine flattens s to a single line of at most max bytes.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = s[:max]
	}
	return s
}

// firstLine returns the first non-blank line of s, flattened.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return oneLine(t, 300)
		}
	}
	return ""
}

// replyUpgrade writes the outcome of an upgrade to the `zpctl upgrade`
// that asked for it, on the connection inherited from the image that
// took the request, and closes it. Best effort: the client may be gone.
func replyUpgrade(fd int, resp *ctlproto.Response) {
	if fd < 0 {
		return
	}
	f := os.NewFile(uintptr(fd), "upgrade-reply")
	if f == nil {
		return
	}
	defer f.Close()
	_ = f.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_ = ctlproto.NewConn(f).WriteResponse(resp)
}

// takeoverReply is the response once a takeover has settled: success
// for an upgrade, failure for a rollback (the upgrade did not happen,
// even though everything is fine again) and for an upgrade that left
// zpinit without its control socket.
func takeoverReply(ri *resumeInfo, restored, started int, socketErr error) *ctlproto.Response {
	if ri.rolledBack != "" {
		return &ctlproto.Response{
			Code: ctlproto.CodeFailed,
			Msg:  fmt.Sprintf("upgrade failed and was rolled back; zpinit %s is still running: %s", version, ri.rolledBack),
		}
	}
	if socketErr != nil {
		// The switch worked and the services are supervised, but this
		// reply is the last thing zpctl will hear: not a success to
		// report as one.
		return &ctlproto.Response{
			Code: ctlproto.CodeFailed,
			Msg: fmt.Sprintf("upgraded to zpinit %s and every service kept running, but the control socket could not be set up (%v): zpctl cannot reach zpinit until the container is restarted",
				version, socketErr),
		}
	}
	msg := fmt.Sprintf("upgraded: zpinit %s -> %s; %d service instance(s) kept running", ri.state.FromVersion, version, restored)
	if started > 0 {
		msg += fmt.Sprintf(", %d started", started)
	}
	return &ctlproto.Response{Code: ctlproto.CodeOK, Msg: msg}
}

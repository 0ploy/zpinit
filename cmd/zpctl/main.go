package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

var version = "dev"

const defaultSocket = "/run/zpinit.sock"

func main() {
	var (
		showVersion bool
		socket      string
		colorMode   string
	)
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.StringVar(&socket, "socket", "", "control socket `path` (default $ZPINIT_SOCKET or "+defaultSocket+")")
	flag.StringVar(&colorMode, "color", "auto", "colour the output: `when` is auto, always or never")
	flag.Usage = usage
	flag.Parse()

	if showVersion {
		fmt.Println(version)
		return
	}

	// Socket resolution precedence: explicit --socket flag, then the
	// ZPINIT_SOCKET environment variable, then the compiled-in default.
	// Lets a caller (e.g. a Puppet provider shelling out repeatedly)
	// point every invocation at a non-default socket via the
	// environment instead of threading --socket through each call.
	if socket == "" {
		socket = os.Getenv("ZPINIT_SOCKET")
	}
	if socket == "" {
		socket = defaultSocket
	}
	args := flag.Args()
	if len(args) == 0 {
		usage()
		os.Exit(1)
	}

	// --color is also accepted after the command, where ls, grep and
	// bat users type it. Stripped here so the daemon never sees it.
	args, colorMode, err := extractColorFlag(args, colorMode)
	if err != nil {
		errorf("%v", err)
		os.Exit(ctlproto.CodeFailed)
	}
	if !validColorMode(colorMode) {
		errorf("--color %q: want auto, always or never", colorMode)
		os.Exit(ctlproto.CodeFailed)
	}
	// Decided per stream: `zpctl status | grep RUNNING` pipes stdout
	// but still has a terminal on stderr.
	stdoutColor := colorEnabled(colorMode, isTerminal(os.Stdout), os.Getenv)
	stderrColor = colorEnabled(colorMode, isTerminal(os.Stderr), os.Getenv)

	// Local short-circuit: `zpctl help` (and -h / --help) prints local
	// usage without dialing the socket, so it works in containers where
	// zpinit isn't running yet (e.g. interactive debug shells, image
	// inspection). The daemon-side help endpoint mirrors this list, so
	// nothing is lost by answering locally.
	switch args[0] {
	case "help", "-h", "--help":
		usage()
		return
	}

	// supervisord group:process targets (e.g. `restart worker:*`) are
	// rewritten to native zpinit targets here, client-side, so the
	// daemon only ever sees native syntax and migrating fleets keep
	// working against any daemon version. Done before dialing so a
	// malformed target fails locally without a socket round-trip.
	// (`upgrade` takes a path, not a target: a ':' in it is just a
	// character.)
	if args[0] != "upgrade" {
		translated, err := translateTargets(args[1:])
		if err != nil {
			errorf("%v", err)
			os.Exit(ctlproto.CodeUnknownService)
		}
		args = append(args[:1], translated...)
	}

	// The wire protocol is space-delimited, one request per line: an
	// argument containing whitespace would silently re-split into
	// several arguments (or truncate the request at an embedded
	// newline) on the daemon side. No legal target or flag contains
	// whitespace, so reject locally with a clear message.
	for _, a := range args {
		if strings.ContainsAny(a, " \t\r\n") {
			errorf("argument %q contains whitespace; not representable on the wire", a)
			os.Exit(ctlproto.CodeFailed)
		}
	}

	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		errorf("connect %s: %v", socket, err)
		os.Exit(ctlproto.CodeUnreachable)
	}
	defer conn.Close()

	streaming := isStreamingCmd(args)
	// `start --wait` / `restart --wait` block server-side for up to a
	// service's boot_timeout + [ready].timeout, which can exceed the
	// 30s default. The daemon bounds its own handler and always writes
	// a response, so we just skip the fixed client deadline for these
	// (as we do for streaming) and trust the server-side budget.
	longRunning := !streaming && isWaitCmd(args)
	switch {
	case args[0] == "upgrade":
		// The daemon checks the new binary, comes to rest and replaces
		// itself, and the answer is written by whichever zpinit is in
		// charge afterwards. Longer than the daemon's own bound for all
		// of that, so the daemon's verdict is the one that gets printed.
		_ = conn.SetDeadline(time.Now().Add(150 * time.Second))
	case !streaming && !longRunning:
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	}

	pc := ctlproto.NewConn(conn)
	if err := pc.WriteRequest(&ctlproto.Request{Verb: args[0], Args: args[1:]}); err != nil {
		errorf("send: %v", err)
		os.Exit(ctlproto.CodeUnreachable)
	}

	if streaming {
		runStreamingClient(conn, pc)
		return
	}
	resp, err := pc.ReadResponse()
	if err != nil {
		errorf("read response: %v", err)
		os.Exit(ctlproto.CodeUnreachable)
	}
	body := resp.Body
	if stdoutColor {
		body = colorizeBody(args, body)
	}
	for _, line := range body {
		fmt.Println(line)
	}
	if resp.Code != 0 {
		errorf("%s", resp.Msg)
		os.Exit(resp.Code)
	}
	// Suppress the trivial "ok" status line; print anything else.
	if resp.Msg != "" && resp.Msg != "ok" {
		fmt.Println(resp.Msg)
	}
}

// isStreamingCmd reports whether the verb+args combination expects
// a long-running streaming response. Today only `tail --follow`
// (or its `-f` alias) qualifies; new streaming verbs would be
// added here.
func isStreamingCmd(args []string) bool {
	if args[0] != "tail" {
		return false
	}
	for _, a := range args[1:] {
		if a == "--follow" || a == "-f" {
			return true
		}
	}
	return false
}

// isWaitCmd reports whether the verb+args is a `start --wait` or
// `restart --wait`, which can block server-side past the 30s default
// client deadline. Mirrors the daemon's flag handling (position-
// independent --wait).
func isWaitCmd(args []string) bool {
	if args[0] != "start" && args[0] != "restart" {
		return false
	}
	for _, a := range args[1:] {
		if a == "--wait" {
			return true
		}
	}
	return false
}

// runStreamingClient drives the read side of a streaming response:
// status line first, then body lines printed as they arrive until
// the server writes the terminator or the connection closes.
// Ctrl-C in the shell sends SIGINT to zpctl; the OS tears down the
// socket and the server's write fails on the next body line,
// stopping the follow loop cleanly.
func runStreamingClient(conn net.Conn, pc *ctlproto.Conn) {
	// The body may legitimately stream for hours, but the status line
	// must arrive promptly. Without this deadline, a daemon that
	// accepts the connection and then wedges before responding hangs
	// zpctl forever; the per-line deadline below only starts once the
	// status line is in.
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	code, msg, err := pc.ReadStatusLine()
	if err != nil {
		errorf("read status: %v", err)
		os.Exit(ctlproto.CodeUnreachable)
	}
	if code != 0 {
		errorf("%s", msg)
		// Drain any body the server may emit before its terminator
		// so we don't leave bytes on the wire.
		for {
			_, done, rerr := pc.ReadBodyLine()
			if rerr != nil || done {
				break
			}
		}
		os.Exit(code)
	}
	for {
		// Refresh the read deadline per line so a long pause without
		// log output doesn't time the client out, but a wedged
		// connection still eventually fails.
		_ = conn.SetReadDeadline(time.Now().Add(24 * time.Hour))
		line, done, rerr := pc.ReadBodyLine()
		if rerr != nil {
			// io.EOF without a terminator (server closed mid-stream)
			// is reported as an unclean shutdown so CI loops notice.
			errorf("stream ended: %v", rerr)
			os.Exit(ctlproto.CodeUnreachable)
		}
		if done {
			return
		}
		fmt.Println(line)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `usage: zpctl [--socket PATH] [--color WHEN] COMMAND [ARGS...]

Commands match supervisorctl naming where possible.

Common commands:
  status [--verbose] [--json] [NAME...]
                          list service states; --verbose adds RSS/CPU/fd/spawns;
                          --json emits one JSON object per line (NDJSON)
  start [--wait] NAME[/N] | all
                          start service(s); --wait blocks until RUNNING + ready
  stop NAME[/N] | all     stop service(s)
  restart [--wait] NAME[/N] | all
                          stop then start; --wait blocks until RUNNING + ready
  pid [NAME[/N]]          PID of zpinit or a service replica
  ready [NAME[/N]...]     exit 0 iff selected services are Running and [ready] passed
  resolve NAME            print the service's source TOML path + enabled state (JSON)
  cat NAME...             print the service's source TOML file (as on disk)
  tail [--follow|-f] NAME[/N]
                          dump file-logged stdout (last 8KB); --follow streams new lines
  update [NAME...]        apply config changes (= SIGHUP); with NAME(s), apply only
                          those services' add/remove/restart (global [env] deferred)
  reload [NAME[/N]...]    in-place reload (reload_signal/_command or full restart);
                          no args is equivalent to update
  reread                  dry-run config diff
  signal NAME[/N] SIG     send arbitrary signal
  shutdown                stop supervisor
  upgrade [PATH]          switch the running zpinit to the binary now on disk
                          (PATH, default: where zpinit was started from) without
                          restarting anything; services keep running. Exits 0 when
                          upgraded or already current, 1 when refused (the running
                          zpinit stays in charge)

NAME refers to a service; for services with replicas > 1, NAME selects
every replica and NAME/N selects replica N (0..replicas-1).

supervisord group:process targets are also accepted: NAME:* (and
NAME:NAME) select every replica, and NAME:NAME_N selects replica N.

Socket resolution: --socket PATH, else $ZPINIT_SOCKET, else %s.

Colour: --color auto|always|never, before or after COMMAND. auto (the
default) colours status, cat, reread/update and error messages on a
terminal only, and not at all with NO_COLOR set or TERM=dumb.

Exit codes: 0 ok, 1 operation failed, 2 daemon unreachable,
3 unknown service.

`, defaultSocket)
}

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

var version = "dev"

const defaultSocket = "/run/zpinit.sock"

func main() {
	// Answered before anything is parsed: the words after it are the
	// command line being completed, options and all, not zpctl's own.
	if len(os.Args) > 1 && os.Args[1] == "__complete" {
		runComplete(os.Args[2:], os.Stdout, os.Getenv)
		return
	}

	var (
		showVersion bool
		socket      string
		colorMode   string
	)
	// Parse errors are reported here rather than by the flag package,
	// which would answer a mistyped flag with the whole help text and
	// push its one-line error off the screen. The descriptions live in
	// the Options section of the help (help.go), not here.
	fs := flag.NewFlagSet("zpctl", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&showVersion, "version", false, "")
	fs.StringVar(&socket, "socket", "", "")
	fs.StringVar(&colorMode, "color", "auto", "")
	parseErr := fs.Parse(os.Args[1:])
	// -h / --help: the flag package reports them as ErrHelp.
	wantHelp := errors.Is(parseErr, flag.ErrHelp)
	if parseErr != nil && !wantHelp {
		errorf("%v", parseErr)
		fmt.Fprintln(os.Stderr, "Run 'zpctl help' for usage.")
		// 2 is what the flag package itself exits with on a bad flag.
		os.Exit(2)
	}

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
	args := fs.Args()

	// --color is also accepted after the command, where ls, grep and
	// bat users type it. Stripped here so the daemon never sees it.
	if len(args) > 0 {
		var err error
		args, colorMode, err = extractColorFlag(args, colorMode)
		if err != nil {
			errorf("%v", err)
			os.Exit(ctlproto.CodeFailed)
		}
	}
	if !validColorMode(colorMode) {
		errorf("--color %q: want auto, always or never", colorMode)
		os.Exit(ctlproto.CodeFailed)
	}
	// Decided per stream: `zpctl status | grep RUNNING` pipes stdout
	// but still has a terminal on stderr.
	stdoutColor := colorEnabled(colorMode, isTerminal(os.Stdout), os.Getenv)
	stderrColor = colorEnabled(colorMode, isTerminal(os.Stderr), os.Getenv)

	// Help is answered locally, without dialing the socket, so it works
	// in containers where zpinit isn't running yet (interactive debug
	// shells, image inspection). Asked for, it is the output and goes
	// to stdout (`zpctl help | less`); shown because no command was
	// given, it is a usage error and goes to stderr.
	if wantHelp || (len(args) > 0 && args[0] == "help") {
		printHelp(os.Stdout, stdoutColor)
		return
	}
	if len(args) == 0 {
		printHelp(os.Stderr, stderrColor)
		os.Exit(1)
	}
	// `zpctl stop --help`: answered locally like the help itself, with
	// the lines for that one command.
	if wantsCommandHelp(args[1:]) {
		printCommandHelp(os.Stdout, stdoutColor, args[0])
		return
	}
	// Local as well: the script has to be printable while an image is
	// built, where no zpinit runs.
	if args[0] == "completion" {
		os.Exit(runCompletion(args[1:], os.Stdout))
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
	// Verbs that wait for services to stop, or for one to become
	// ready, run server-side for as long as the daemon budgets them
	// (see isLongRunningCmd), which can exceed the 30s default. The daemon
	// bounds its own handler and always writes a response, so we skip
	// the fixed client deadline for these (as we do for streaming) and
	// trust the server-side budget.
	longRunning := !streaming && isLongRunningCmd(args)
	if !streaming && !longRunning {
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

// isLongRunningCmd reports whether the daemon may legitimately take
// longer than the 30s default client deadline to answer. It lists the
// verbs whose handler waits for services to stop: stop / restart /
// update / reload run for up to stop_timeout plus grace per filename
// group (reload_command adds its own timeout), and `start --wait` /
// `restart --wait` for boot_timeout plus the probe timeout on top.
// With a fixed deadline, `zpctl restart` on a service that needs 30s
// to stop reported "daemon unreachable" (exit 2) while the daemon went
// on to finish the restart. `stop --no-wait` and `shutdown` are not in
// the list: the daemon answers both as soon as the request is queued.
func isLongRunningCmd(args []string) bool {
	switch args[0] {
	case "restart", "update", "reload":
		return true
	case "stop":
		for _, a := range args[1:] {
			if a == "--no-wait" {
				return false
			}
		}
		return true
	case "upgrade":
		// The daemon checks the new binary, comes to rest and replaces
		// itself; the answer is written by whichever zpinit is in charge
		// afterwards. If none is, the connection closes with it.
		return true
	case "start":
		// Position-independent --wait, like the daemon's flag handling.
		for _, a := range args[1:] {
			if a == "--wait" {
				return true
			}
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

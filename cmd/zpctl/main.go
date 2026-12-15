package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

var version = "dev"

const defaultSocket = "/run/zpinit.sock"

// codeInterrupted is what a command returns when Ctrl-C at the prompt
// cut it short (128 + SIGINT, as a shell reports it). Only the prompt
// sees it: without one, SIGINT ends zpctl itself.
const codeInterrupted = 130

// client runs commands against one zpinit. A plain `zpctl COMMAND`
// runs one and exits with its code; the prompt runs one per line.
type client struct {
	socket string
	// colorMode is the --color given before the command. A --color
	// after the command overrides it for that command only.
	colorMode string
	stdout    io.Writer

	// The connection of the running command, for interrupt to close.
	mu          sync.Mutex
	conn        net.Conn
	interrupted bool
}

func main() {
	os.Exit(run(os.Args[1:]))
}

// run is zpctl: it returns the exit code.
func run(argv []string) int {
	// Answered before anything is parsed: the words after it are the
	// command line being completed, options and all, not zpctl's own.
	if len(argv) > 0 && argv[0] == "__complete" {
		runComplete(argv[1:], os.Stdout, os.Getenv)
		return 0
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
	parseErr := fs.Parse(argv)
	// -h / --help: the flag package reports them as ErrHelp.
	wantHelp := errors.Is(parseErr, flag.ErrHelp)
	if parseErr != nil && !wantHelp {
		errorf("%v", parseErr)
		fmt.Fprintln(os.Stderr, "Run 'zpctl help' for usage.")
		// 2 is what the flag package itself exits with on a bad flag.
		return 2
	}

	if showVersion {
		fmt.Println(version)
		return 0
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
	c := &client{socket: socket, colorMode: colorMode, stdout: os.Stdout}
	args := fs.Args()
	if wantHelp {
		args = []string{"help"}
	}
	if len(args) > 0 {
		return c.command(args)
	}

	if _, ok := c.useColor(colorMode); !ok {
		return ctlproto.CodeFailed
	}
	// No command, and somebody at a terminal to type one: the prompt,
	// as supervisorctl has it. Anything else that runs zpctl without
	// a command (a script, a pipe) made a mistake and gets the help
	// as a usage error on stderr.
	if canPrompt(os.Stdin, os.Stdout, os.Getenv) {
		return c.runPrompt(os.Stdin, os.Stdout)
	}
	printHelp(os.Stderr, stderrColor)
	return 1
}

// useColor decides, for one command, whether stdout takes colour, and
// sets the same for stderr (errorf reads stderrColor). It is decided
// per stream: `zpctl status | grep RUNNING` pipes stdout but still
// has a terminal on stderr. ok is false, with the error printed, when
// mode is not a --color value.
func (c *client) useColor(mode string) (stdoutColor, ok bool) {
	if !validColorMode(mode) {
		errorf("--color %q: want auto, always or never", mode)
		return false, false
	}
	stderrColor = colorEnabled(mode, isTerminal(os.Stderr), os.Getenv)
	return colorEnabled(mode, isTerminal(os.Stdout), os.Getenv), true
}

// command runs one command, args[0] being its name, and returns its
// exit code.
func (c *client) command(args []string) int {
	c.mu.Lock()
	c.interrupted = false
	c.mu.Unlock()

	// --color is also accepted after the command, where ls, grep and
	// bat users type it. Stripped here so the daemon never sees it.
	args, colorMode, err := extractColorFlag(args, c.colorMode)
	if err != nil {
		errorf("%v", err)
		return ctlproto.CodeFailed
	}
	stdoutColor, ok := c.useColor(colorMode)
	if !ok {
		return ctlproto.CodeFailed
	}

	// Help is answered locally, without dialing the socket, so it works
	// in containers where zpinit isn't running yet (interactive debug
	// shells, image inspection).
	if args[0] == "help" {
		printHelp(c.stdout, stdoutColor)
		return 0
	}
	// `zpctl stop --help`: answered locally like the help itself, with
	// the lines for that one command.
	if wantsCommandHelp(args[1:]) {
		printCommandHelp(c.stdout, stdoutColor, args[0])
		return 0
	}
	// Local as well: the script has to be printable while an image is
	// built, where no zpinit runs.
	if args[0] == "completion" {
		return runCompletion(args[1:], c.stdout)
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
			return ctlproto.CodeUnknownService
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
			return ctlproto.CodeFailed
		}
	}

	conn, err := net.DialTimeout("unix", c.socket, 5*time.Second)
	if err != nil {
		errorf("connect %s: %v", c.socket, err)
		return ctlproto.CodeUnreachable
	}
	defer conn.Close()
	c.setConn(conn)
	defer c.setConn(nil)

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
		return c.ioFailed("send", err)
	}

	if streaming {
		return c.runStreamingClient(conn, pc)
	}
	resp, err := pc.ReadResponse()
	if err != nil {
		return c.ioFailed("read response", err)
	}
	body := resp.Body
	if stdoutColor {
		body = colorizeBody(args, body)
	}
	for _, line := range body {
		fmt.Fprintln(c.stdout, line)
	}
	if resp.Code != 0 {
		errorf("%s", resp.Msg)
		return resp.Code
	}
	// Suppress the trivial "ok" status line; print anything else.
	if resp.Msg != "" && resp.Msg != "ok" {
		fmt.Fprintln(c.stdout, resp.Msg)
	}
	return 0
}

// setConn records the connection of the running command, nil when it
// is done. A connection that arrives after the interrupt is closed
// right away.
func (c *client) setConn(conn net.Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conn = conn
	if conn != nil && c.interrupted {
		conn.Close()
	}
}

// interrupt cuts the running command short: its connection is closed,
// which ends whatever read it is waiting in. zpinit carries on with
// what it was asked to do (a stop still stops), as it does when
// Ctrl-C ends a plain `zpctl stop`. Called from the prompt's signal
// handler; between two commands it does nothing.
func (c *client) interrupt() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.interrupted = true
	if c.conn != nil {
		c.conn.Close()
	}
}

// ioFailed turns a failed read or write on the connection into an
// exit code. After an interrupt the failure is the closed connection
// and not worth a message.
func (c *client) ioFailed(what string, err error) int {
	c.mu.Lock()
	interrupted := c.interrupted
	c.mu.Unlock()
	if interrupted {
		return codeInterrupted
	}
	errorf("%s: %v", what, err)
	return ctlproto.CodeUnreachable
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
// stopping the follow loop cleanly. At the prompt Ctrl-C closes the
// connection instead (interrupt), with the same effect on the server.
func (c *client) runStreamingClient(conn net.Conn, pc *ctlproto.Conn) int {
	// The body may legitimately stream for hours, but the status line
	// must arrive promptly. Without this deadline, a daemon that
	// accepts the connection and then wedges before responding hangs
	// zpctl forever; the per-line deadline below only starts once the
	// status line is in.
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	code, msg, err := pc.ReadStatusLine()
	if err != nil {
		return c.ioFailed("read status", err)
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
		return code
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
			return c.ioFailed("stream ended", rerr)
		}
		if done {
			return 0
		}
		fmt.Fprintln(c.stdout, line)
	}
}

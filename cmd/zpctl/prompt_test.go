package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

// promptTestCandidates stands in for client.promptCandidates: three
// commands, and two services after a command.
func promptTestCandidates(words []string) []string {
	cur := words[len(words)-1]
	if len(words) == 1 {
		return matching([]string{"start", "status", "stop"}, cur)
	}
	return matching([]string{"web", "worker/0", "worker/1"}, cur)
}

func TestCompleteLine(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		pos      int
		wantLine string
		wantPos  int
		wantList []string
	}{
		{name: "one candidate gets a space", line: "sto", pos: 3, wantLine: "stop ", wantPos: 5},
		{name: "several: the shared part", line: "s", pos: 1, wantLine: "st", wantPos: 2},
		{name: "nothing shared left: list", line: "st", pos: 2, wantLine: "st", wantPos: 2, wantList: []string{"start", "status", "stop"}},
		{name: "empty line lists the commands", line: "", pos: 0, wantLine: "st", wantPos: 2},
		{name: "no candidate", line: "x", pos: 1, wantLine: "x", wantPos: 1},
		{name: "second word", line: "stop we", pos: 7, wantLine: "stop web ", wantPos: 9},
		{name: "second word, shared part", line: "stop wo", pos: 7, wantLine: "stop worker/", wantPos: 12},
		{name: "after a space: every name", line: "stop ", pos: 5, wantLine: "stop w", wantPos: 6},
		{name: "replica list", line: "stop worker/", pos: 12, wantLine: "stop worker/", wantPos: 12, wantList: []string{"worker/0", "worker/1"}},
		// The cursor is in the middle: the rest of the line stays, and
		// its space is not doubled.
		{name: "cursor inside the line", line: "sto web", pos: 3, wantLine: "stop web", wantPos: 4},
		{name: "several spaces", line: "stop   we", pos: 9, wantLine: "stop   web ", wantPos: 11},
	}
	for _, c := range cases {
		line, pos, list := completeLine(c.line, c.pos, promptTestCandidates)
		if line != c.wantLine || pos != c.wantPos || !reflect.DeepEqual(list, c.wantList) {
			t.Errorf("%s: completeLine(%q, %d) = %q, %d, %q; want %q, %d, %q",
				c.name, c.line, c.pos, line, pos, list, c.wantLine, c.wantPos, c.wantList)
		}
	}
}

func TestCommonPrefix(t *testing.T) {
	cases := []struct {
		words []string
		want  string
	}{
		{[]string{"start", "status", "stop"}, "st"},
		{[]string{"worker/0", "worker/1"}, "worker/"},
		{[]string{"web"}, "web"},
		{[]string{"cat", "pid"}, ""},
	}
	for _, c := range cases {
		if got := commonPrefix(c.words); got != c.want {
			t.Errorf("commonPrefix(%q) = %q, want %q", c.words, got, c.want)
		}
	}
}

func TestColumns(t *testing.T) {
	words := []string{"cron", "web", "worker/0", "worker/1"}
	cases := []struct {
		width int
		want  string
	}{
		{80, "cron      web       worker/0  worker/1\n"},
		{20, "cron      web\nworker/0  worker/1\n"},
		{25, "cron      web\nworker/0  worker/1\n"},
		// Narrower than one column: one word per row, never zero.
		{5, "cron\nweb\nworker/0\nworker/1\n"},
		{0, "cron\nweb\nworker/0\nworker/1\n"},
	}
	for _, c := range cases {
		if got := columns(words, c.width); got != c.want {
			t.Errorf("columns(width %d) = %q, want %q", c.width, got, c.want)
		}
	}
}

func TestPromptHistory(t *testing.T) {
	h := &promptHistory{}
	for _, line := range []string{"status", "", "   ", "status", " stop web ", "status"} {
		h.Add(line)
	}
	var got []string
	for i := 0; i < h.Len(); i++ {
		got = append(got, h.At(i))
	}
	// Newest first; no empty line, no immediate repeat.
	if want := []string{"status", "stop web", "status"}; !reflect.DeepEqual(got, want) {
		t.Errorf("history = %q, want %q", got, want)
	}

	for i := 0; i < promptHistoryMax+10; i++ {
		h.Add(strings.Repeat("x", i+1))
	}
	if h.Len() != promptHistoryMax {
		t.Errorf("history holds %d lines, limit %d", h.Len(), promptHistoryMax)
	}
}

// keystrokes is a terminal's input: every Read returns one of the
// chunks, as a terminal delivers one key (or one paste) at a time.
type keystrokes struct {
	chunks []string
}

func (k *keystrokes) Read(p []byte) (int, error) {
	if len(k.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, k.chunks[0])
	k.chunks = k.chunks[1:]
	return n, nil
}

// testTermLines runs the real line editor over typed chunks. raw
// counts how often the terminal is in raw mode: it must be 0 again
// after every line.
func testTermLines(chunks ...string) (lines *termLines, out *bytes.Buffer, raw *int) {
	out = &bytes.Buffer{}
	raw = new(int)
	return &termLines{
		in:  &keystrokes{chunks: chunks},
		out: out,
		makeRaw: func() (func(), error) {
			*raw++
			return func() { *raw-- }, nil
		},
		size:       func() (int, int, error) { return 80, 24, nil },
		candidates: promptTestCandidates,
		history:    &promptHistory{},
	}, out, raw
}

func TestTermLines(t *testing.T) {
	const up = "\x1b[A"
	type result struct {
		line string
		err  error
	}
	cases := []struct {
		name   string
		chunks []string
		want   []result
	}{
		{"a line, then the end of input",
			[]string{"status\r"},
			[]result{{"status", nil}, {"", io.EOF}}},
		{"two lines pasted at once",
			[]string{"status\rstop web\r"},
			[]result{{"status", nil}, {"stop web", nil}}},
		{"Tab completes command and name",
			[]string{"sto", "\t", "we", "\t", "\r"},
			[]result{{"stop web ", nil}}},
		{"Ctrl-C drops the line and the prompt goes on",
			[]string{"stop we", "\x03", "status\r"},
			[]result{{"", errInterrupted}, {"status", nil}}},
		{"Ctrl-C on an empty line",
			[]string{"\x03", "\x03", "status\r"},
			[]result{{"", errInterrupted}, {"", errInterrupted}, {"status", nil}}},
		{"Ctrl-C pasted behind a line still only interrupts",
			[]string{"status\r\x03", "stop web\r"},
			[]result{{"status", nil}, {"", errInterrupted}, {"stop web", nil}}},
		{"Ctrl-D on an empty line is the end",
			[]string{"\x04"},
			[]result{{"", io.EOF}}},
		{"Ctrl-D inside a line deletes a character",
			[]string{"statusx", "\x1b[D", "\x04", "\r"},
			[]result{{"status", nil}}},
		{"Up brings back the previous command",
			[]string{"stop web\r", up, "\r"},
			[]result{{"stop web", nil}, {"stop web", nil}}},
		// x/term swallows a Ctrl-C behind Esc as part of an escape
		// sequence, up to the next letter. It must not be remembered.
		{"a swallowed Ctrl-C does not turn Ctrl-D into Ctrl-C",
			[]string{"\x1b", "\x03", "a", "\r", "\x04"},
			[]result{{"", nil}, {"", io.EOF}}},
		// A terminal left in bracketed paste mode by another program.
		{"a line pasted in bracketed paste mode",
			[]string{"\x1b[200~status\r\x1b[201~", "stop web\r"},
			[]result{{"status", nil}, {"stop web", nil}}},
		{"history survives Ctrl-C",
			[]string{"stop web\r", "\x03", up, "\r"},
			[]result{{"stop web", nil}, {"", errInterrupted}, {"stop web", nil}}},
	}
	for _, c := range cases {
		lines, _, raw := testTermLines(c.chunks...)
		for i, want := range c.want {
			line, err := lines.readLine()
			if line != want.line || !errors.Is(err, want.err) {
				t.Errorf("%s: line %d = %q, %v; want %q, %v", c.name, i+1, line, err, want.line, want.err)
			}
			if *raw != 0 {
				t.Errorf("%s: terminal left in raw mode after line %d", c.name, i+1)
			}
		}
	}
}

func TestTermLinesOutput(t *testing.T) {
	// Several candidates and nothing to insert: they are listed, and
	// the line is still there to finish.
	lines, out, _ := testTermLines("stop worker/", "\t", "1\r")
	line, err := lines.readLine()
	if line != "stop worker/1" || err != nil {
		t.Fatalf("line = %q, %v", line, err)
	}
	if !strings.Contains(out.String(), "worker/0  worker/1\r\n") {
		t.Errorf("candidates not listed: %q", out.String())
	}
	if !strings.HasPrefix(out.String(), promptText) {
		t.Errorf("output does not start with the prompt: %q", out.String())
	}

	// Ctrl-C and Ctrl-D both leave the cursor at the start of a new
	// line; a raw terminal needs the carriage return spelled out.
	lines, out, _ = testTermLines("sto", "\x03", "\x04")
	_, _ = lines.readLine()
	if !strings.HasSuffix(out.String(), "sto^C\r\n\x1b[J") {
		t.Errorf("after Ctrl-C: %q", out.String())
	}
	_, _ = lines.readLine()
	if !strings.HasSuffix(out.String(), promptText+"\r\n") {
		t.Errorf("after Ctrl-D: %q", out.String())
	}
}

func TestTermLinesRawModeFails(t *testing.T) {
	lines, _, _ := testTermLines("status\r")
	boom := errors.New("not a terminal")
	lines.makeRaw = func() (func(), error) { return nil, boom }
	if _, err := lines.readLine(); !errors.Is(err, boom) {
		t.Errorf("readLine = %v, want the raw mode error", err)
	}
}

// fakeZpinit answers every request on a unix socket through answer
// and passes each request on. A nil answer keeps the connection open
// without a response until the client hangs up.
func fakeZpinit(t *testing.T, answer func(*ctlproto.Request) *ctlproto.Response) (socket string, got <-chan *ctlproto.Request) {
	t.Helper()
	socket = filepath.Join(shortTempDir(t), "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan *ctlproto.Request, 16)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				pc := ctlproto.NewConn(conn)
				req, err := pc.ReadRequest()
				if err != nil {
					return
				}
				resp := answer(req)
				ch <- req
				if resp == nil {
					_, _ = io.Copy(io.Discard, conn)
					return
				}
				_ = pc.WriteResponse(resp)
			}()
		}
	}()
	return socket, ch
}

// scriptedLines is a lineReader that plays back lines and errors.
type scriptedLines struct {
	lines []any // string or error
}

func (s *scriptedLines) readLine() (string, error) {
	if len(s.lines) == 0 {
		return "", io.EOF
	}
	next := s.lines[0]
	s.lines = s.lines[1:]
	if err, ok := next.(error); ok {
		return "", err
	}
	return next.(string), nil
}

func requestLine(r *ctlproto.Request) string {
	return strings.Join(append([]string{r.Verb}, r.Args...), " ")
}

func TestPrompt(t *testing.T) {
	socket, got := fakeZpinit(t, func(req *ctlproto.Request) *ctlproto.Response {
		switch req.Verb {
		case "status":
			return &ctlproto.Response{Code: ctlproto.CodeOK, Msg: "ok", Body: []string{"web  RUNNING  pid 7"}}
		case "stop":
			return &ctlproto.Response{Code: ctlproto.CodeUnknownService, Msg: "unknown service: nope"}
		}
		return &ctlproto.Response{Code: ctlproto.CodeOK, Msg: req.Args[0] + ": started"}
	})
	var out bytes.Buffer
	c := &client{socket: socket, colorMode: "never", stdout: &out}
	lines := &scriptedLines{lines: []any{
		"",                // Enter on an empty line
		"   ",             //
		"stop nope",       // a failing command does not end the prompt
		errInterrupted,    // nor does Ctrl-C
		"  start   web  ", // extra spaces
		"start worker:*",  // supervisord spelling, translated as on the command line
		"stop --help",     // answered locally
		"--help",          // not a command: the help
		"?",
		"quit", //
		"start never-reached",
	}}
	if code := c.prompt(lines); code != 0 {
		t.Errorf("prompt = %d, want 0", code)
	}

	// The status first, as supervisorctl shows it, then one request
	// per command line.
	want := []string{"status", "stop nope", "start web", "start worker"}
	for _, w := range want {
		select {
		case req := <-got:
			if requestLine(req) != w {
				t.Errorf("request %q, want %q", requestLine(req), w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no request for %q", w)
		}
	}
	select {
	case req := <-got:
		t.Errorf("unexpected request %q", requestLine(req))
	default:
	}

	for _, w := range []string{"web  RUNNING  pid 7\n", "web: started\n", "Usage: zpctl stop NAME[/N]...\n"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
	// --help and ? each print the help, followed by how to leave.
	if n := strings.Count(out.String(), "Usage: zpctl [OPTIONS]"); n != 2 {
		t.Errorf("the help was printed %d times, want 2", n)
	}
	if n := strings.Count(out.String(), "\nLeave the prompt with exit, quit or Ctrl-D.\n"); n != 2 {
		t.Errorf("the hint on leaving was printed %d times, want 2", n)
	}
}

func TestPromptLeaves(t *testing.T) {
	for _, last := range []any{"exit", "quit", "exit now", io.EOF} {
		c := &client{socket: filepath.Join(shortTempDir(t), "none"), colorMode: "never", stdout: io.Discard}
		// No zpinit behind the socket: the prompt opens all the same.
		if code := c.prompt(&scriptedLines{lines: []any{"status", last}}); code != 0 {
			t.Errorf("prompt left by %v = %d, want 0", last, code)
		}
	}
	c := &client{socket: filepath.Join(shortTempDir(t), "none"), colorMode: "never", stdout: io.Discard}
	if code := c.prompt(&scriptedLines{lines: []any{errors.New("terminal gone")}}); code != ctlproto.CodeFailed {
		t.Errorf("prompt after a read error = %d, want %d", code, ctlproto.CodeFailed)
	}
}

func TestPromptCandidates(t *testing.T) {
	socket, _ := fakeZpinit(t, func(*ctlproto.Request) *ctlproto.Response {
		return &ctlproto.Response{Code: ctlproto.CodeOK, Msg: "ok", Body: []string{
			`{"name":"web","service":"web"}`,
			`{"name":"worker/0","service":"worker"}`,
			`{"name":"worker/1","service":"worker"}`,
		}}
	})
	c := &client{socket: socket}
	cases := []struct {
		words []string
		want  []string
	}{
		{[]string{"st"}, []string{"start", "status", "stop"}},
		// Only at the prompt.
		{[]string{"ex"}, []string{"exit"}},
		{[]string{"q"}, []string{"quit"}},
		// zpctl's own options belong on the command line.
		{[]string{"--"}, nil},
		{[]string{"--socket", ""}, nil},
		// Names come from the session's socket.
		{[]string{"stop", "w"}, []string{"web", "worker", "worker/0", "worker/1"}},
		{[]string{"tail", "w"}, []string{"web", "worker/0", "worker/1"}},
		{[]string{"stop", "--"}, []string{"--color", "--no-wait"}},
		{[]string{"upgrade", ""}, nil},
	}
	for _, tc := range cases {
		if got := c.promptCandidates(tc.words); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("promptCandidates(%q) = %q, want %q", tc.words, got, tc.want)
		}
	}
	if got := c.promptCandidates(nil); len(got) < 10 {
		t.Errorf("an empty line offers %q, want every command", got)
	}
}

func TestCommandInterrupted(t *testing.T) {
	// zpinit took the request and is busy with it: a stop that waits,
	// or a tail that follows.
	for _, args := range [][]string{{"stop", "web"}, {"tail", "-f", "web"}} {
		socket, got := fakeZpinit(t, func(*ctlproto.Request) *ctlproto.Response { return nil })
		c := &client{socket: socket, colorMode: "never", stdout: io.Discard}
		done := make(chan int, 1)
		go func() { done <- c.command(args) }()
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatalf("%v: request never arrived", args)
		}
		c.interrupt()
		select {
		case code := <-done:
			if code != codeInterrupted {
				t.Errorf("%v: interrupted command = %d, want %d", args, code, codeInterrupted)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%v: command did not return after the interrupt", args)
		}

		// The next command starts clean.
		socket, _ = fakeZpinit(t, func(*ctlproto.Request) *ctlproto.Response {
			return &ctlproto.Response{Code: ctlproto.CodeOK, Msg: "ok"}
		})
		c.socket = socket
		if code := c.command([]string{"status"}); code != 0 {
			t.Errorf("%v: command after an interrupt = %d, want 0", args, code)
		}
	}

	// Between two commands an interrupt has nothing to end.
	c := &client{colorMode: "never", stdout: io.Discard}
	c.interrupt()

	// An interrupt that arrives while the connection is still being
	// made closes it as soon as it is there.
	here, there := net.Pipe()
	defer there.Close()
	c.setConn(here)
	if _, err := here.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("write on a connection that came after the interrupt = %v, want it closed", err)
	}
}

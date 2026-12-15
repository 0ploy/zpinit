package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/0ploy/zpinit/internal/ctlproto"
	"golang.org/x/term"
)

// The prompt is `zpctl` without a command on a terminal: one command
// per line until exit, as supervisorctl has it. It adds nothing to the
// protocol. Every line is run exactly like `zpctl LINE` (client.command),
// over a connection of its own.
//
// The line editor is golang.org/x/term's: history on the arrow keys,
// the usual Ctrl keys, and a hook for Tab. It needs the terminal in
// raw mode, where the kernel neither echoes nor turns "\n" into
// "\r\n", so raw mode lasts only while a line is being typed. A
// command prints to an ordinary terminal, and Ctrl-C while it runs is
// an ordinary SIGINT.

const promptText = "zpctl> "

// promptCommands only exist at the prompt.
var promptCommands = []string{"exit", "quit"}

// errInterrupted is readLine's answer to Ctrl-C: the line is dropped
// and the prompt goes on, as in a shell.
var errInterrupted = errors.New("interrupted")

// lineReader is where the prompt gets its lines. io.EOF means the
// user is done (Ctrl-D, or the terminal is gone).
type lineReader interface {
	readLine() (string, error)
}

// canPrompt reports whether somebody can type at in and read out, on
// a terminal that takes the line editor's escape sequences (TERM=dumb,
// as in an Emacs shell buffer, does not).
func canPrompt(in, out *os.File, getenv func(string) string) bool {
	return term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(out.Fd())) && getenv("TERM") != "dumb"
}

// runPrompt is the prompt on a real terminal. It returns zpctl's exit
// code.
func (c *client) runPrompt(in, out *os.File) int {
	fd := int(in.Fd())
	cooked, err := term.GetState(fd)
	if err != nil {
		errorf("terminal: %v", err)
		return ctlproto.CodeFailed
	}

	// Ctrl-C while a command runs ends that command, not the prompt.
	// (While a line is typed the terminal is raw and Ctrl-C is a key,
	// see termLines.) A signal that does end zpctl must not leave the
	// user's shell with a raw terminal.
	sigc := make(chan os.Signal, 2)
	signal.Notify(sigc, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigc)
	go func() {
		for sig := range sigc {
			if sig == os.Interrupt {
				c.interrupt()
				continue
			}
			_ = term.Restore(fd, cooked)
			// The user's shell prompt comes next, on a line of its own.
			fmt.Fprintln(out)
			os.Exit(128 + int(sig.(syscall.Signal)))
		}
	}()

	lines := &termLines{
		in:  in,
		out: out,
		makeRaw: func() (func(), error) {
			if _, err := term.MakeRaw(fd); err != nil {
				return nil, err
			}
			return func() { _ = term.Restore(fd, cooked) }, nil
		},
		size:       func() (int, int, error) { return terminalSize(int(out.Fd())) },
		candidates: c.promptCandidates,
		history:    &promptHistory{},
	}
	return c.prompt(lines)
}

// terminalSize is term.GetSize, except that a terminal without a size
// is an error. `docker exec -it` sets the size only after the command
// has started, so the first look can find 0x0, and an editor told the
// line is 0 columns wide wraps after every character.
func terminalSize(fd int) (width, height int, err error) {
	width, height, err = term.GetSize(fd)
	if err == nil && (width <= 0 || height <= 0) {
		err = errors.New("terminal has no size")
	}
	return width, height, err
}

// prompt runs commands from lines until the user leaves. The exit
// code of a command stays inside: a prompt that was left on purpose
// exits 0.
func (c *client) prompt(lines lineReader) int {
	// supervisorctl opens with the status; so does zpctl. Without a
	// zpinit this is the "connect" error, and the prompt opens anyway.
	c.command([]string{"status"})
	for {
		line, err := lines.readLine()
		switch {
		case errors.Is(err, errInterrupted):
			continue
		case errors.Is(err, io.EOF):
			return 0
		case err != nil:
			errorf("read: %v", err)
			return ctlproto.CodeFailed
		}
		args := strings.Fields(line)
		if len(args) == 0 {
			continue
		}
		switch args[0] {
		case "exit", "quit":
			return 0
		case "-h", "--help", "?":
			// What one types when lost. As a command these would go
			// to zpinit and come back as "unknown command".
			args = []string{"help"}
		}
		code := c.command(args)
		switch {
		case code == codeInterrupted:
			// The terminal echoed "^C" and left the cursor behind it.
			fmt.Fprintln(c.stdout)
		case args[0] == "help" && code == 0:
			// The help is the command line's; this is the one thing
			// it cannot know.
			fmt.Fprintln(c.stdout, "\nLeave the prompt with exit, quit or Ctrl-D.")
		}
	}
}

// promptCandidates answers Tab at the prompt. words are the words
// before the cursor; the last one is being completed and may be
// empty. It is the shell completion (completeWords) minus what only
// makes sense on a command line: zpctl's own options are fixed for
// the session, so the first word is always a command.
func (c *client) promptCandidates(words []string) []string {
	if len(words) <= 1 {
		cur := strings.Join(words, "")
		if strings.HasPrefix(cur, "-") {
			return nil
		}
		return matching(append(completionVerbs(), promptCommands...), cur)
	}
	if strings.HasPrefix(words[0], "-") {
		return nil
	}
	// A file name (upgrade PATH) is not completed here.
	candidates, _ := completeWords(words, func(string) []serviceRow {
		return queryServices(c.socket)
	})
	return candidates
}

// termLines reads lines from a terminal with x/term's line editor.
type termLines struct {
	in  io.Reader
	out io.Writer
	// makeRaw puts the terminal into raw mode and returns the way
	// back.
	makeRaw func() (restore func(), err error)
	// size is the terminal's width and height.
	size func() (width, height int, err error)
	// candidates answers Tab, see client.promptCandidates.
	candidates func(words []string) []string
	history    *promptHistory

	keys ctrlCWatch
	t    *term.Terminal
}

func (l *termLines) readLine() (string, error) {
	restore, err := l.makeRaw()
	if err != nil {
		return "", err
	}
	defer restore()

	if l.t == nil {
		l.keys.r = l.in
		l.t = term.NewTerminal(struct {
			io.Reader
			io.Writer
		}{&l.keys, l.out}, promptText)
		l.t.History = l.history
		l.t.AutoCompleteCallback = l.onKey
	}
	// Asked for every line: the window may have been resized while a
	// command ran.
	if w, h, err := l.size(); err == nil {
		_ = l.t.SetSize(w, h)
	}

	line, err := l.t.ReadLine()
	// ErrPasteIndicator comes with the line, for a terminal that was
	// left in bracketed paste mode and marks a pasted line as such.
	if err == nil || errors.Is(err, term.ErrPasteIndicator) {
		return line, nil
	}
	// x/term answers both Ctrl-C and Ctrl-D with io.EOF. A shell user
	// presses Ctrl-C to throw a line away, not to leave, so the two
	// are told apart by the key that was read. After Ctrl-C the
	// editor still holds the dropped line and the key itself; a new
	// one starts clean.
	if l.keys.seen {
		l.keys.seen = false
		l.t = nil
		// A dropped line that wrapped may reach below the cursor:
		// erase from the new line to the end of the screen.
		fmt.Fprint(l.out, "^C\r\n\x1b[J")
		return "", errInterrupted
	}
	if errors.Is(err, io.EOF) {
		// Ctrl-D leaves the cursor behind the prompt.
		fmt.Fprint(l.out, "\r\n")
	}
	return "", err
}

// onKey is x/term's hook, called for every key. Tab completes the
// word before the cursor: with one candidate it is inserted, with
// several the part they share, and when that adds nothing they are
// listed above the line.
func (l *termLines) onKey(line string, pos int, key rune) (string, int, bool) {
	if key != '\t' {
		return "", 0, false
	}
	newLine, newPos, list := completeLine(line, pos, l.candidates)
	if list != nil {
		width, _, err := l.size()
		if err != nil {
			width = 80
		}
		// Write clears the line being typed, prints, and puts the
		// line back.
		_, _ = l.t.Write([]byte(columns(list, width)))
		return "", 0, false
	}
	return newLine, newPos, newLine != line
}

// ctrlCWatch passes a terminal's input through and notes whether the
// last read held a Ctrl-C. Only the last one: x/term does not turn
// every Ctrl-C into its io.EOF (behind an Esc it is swallowed as part
// of an escape sequence), and one that was left noted would make the
// next Ctrl-D look like Ctrl-C.
type ctrlCWatch struct {
	r    io.Reader
	seen bool
}

func (w *ctrlCWatch) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	w.seen = bytes.IndexByte(p[:n], 0x03) >= 0
	return n, err
}

// completeLine completes the word that ends at pos (a byte offset
// into line). It returns the changed line and cursor, or, when there
// are several candidates and nothing more to insert, the candidates
// to show.
func completeLine(line string, pos int, candidates func(words []string) []string) (newLine string, newPos int, list []string) {
	head := line[:pos]
	start := strings.LastIndexAny(head, " \t") + 1
	cur := head[start:]
	found := candidates(append(strings.Fields(head[:start]), cur))

	var insert string
	switch len(found) {
	case 0:
		return line, pos, nil
	case 1:
		insert = found[0]
		// The word is complete: on to the next one, unless a space is
		// already there.
		if !strings.HasPrefix(line[pos:], " ") {
			insert += " "
		}
	default:
		insert = commonPrefix(found)
		if insert == cur {
			return line, pos, found
		}
	}
	return line[:start] + insert + line[pos:], start + len(insert), nil
}

// commonPrefix returns what all of words start with.
func commonPrefix(words []string) string {
	prefix := words[0]
	for _, w := range words[1:] {
		for !strings.HasPrefix(w, prefix) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	return prefix
}

// columns lays words out in rows of equal-width columns that fit
// width, each row ending in a newline.
func columns(words []string, width int) string {
	col := 0
	for _, w := range words {
		col = max(col, len(w))
	}
	col += 2
	perRow := max(width/col, 1)
	var b strings.Builder
	for i, w := range words {
		last := i == len(words)-1 || (i+1)%perRow == 0
		if last {
			b.WriteString(w + "\n")
		} else {
			fmt.Fprintf(&b, "%-*s", col, w)
		}
	}
	return b.String()
}

// promptHistory is the lines the arrow keys bring back. Unlike
// x/term's own it leaves out empty lines and a line that repeats the
// one before, so Up is always the previous different command.
type promptHistory struct {
	lines []string // oldest first
}

const promptHistoryMax = 200

func (h *promptHistory) Add(entry string) {
	entry = strings.TrimSpace(entry)
	if entry == "" || (len(h.lines) > 0 && h.lines[len(h.lines)-1] == entry) {
		return
	}
	h.lines = append(h.lines, entry)
	if len(h.lines) > promptHistoryMax {
		h.lines = h.lines[1:]
	}
}

func (h *promptHistory) Len() int { return len(h.lines) }

// At returns an entry, 0 being the newest.
func (h *promptHistory) At(idx int) string { return h.lines[len(h.lines)-1-idx] }

package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Colour is purely a client-side rendering concern. The daemon formats
// its responses without knowing where the client's stdout points, and
// the wire stays plain text so a piped consumer (and any older or
// newer daemon) sees exactly what it always did. Everything here only
// ever wraps the daemon's bytes in escape codes; it never rewrites
// them.

const (
	ansiReset    = "\x1b[0m"
	ansiBold     = "\x1b[1m"
	ansiRed      = "\x1b[31m"
	ansiBoldRed  = "\x1b[1;31m"
	ansiGreen    = "\x1b[32m"
	ansiYellow   = "\x1b[33m"
	ansiCyan     = "\x1b[36m"
	ansiBoldBlue = "\x1b[1;34m"
	// Faint rather than a grey foreground: a grey from the 16-colour
	// palette is the background colour in some themes (Solarized dark)
	// and would make comments invisible there.
	ansiFaint = "\x1b[2m"
)

// stateColors maps the supervisord state names the daemon prints in
// the second status column. A state missing here (UNKNOWN, or one a
// newer daemon introduces) is printed uncoloured.
var stateColors = map[string]string{
	"RUNNING":  ansiGreen,
	"STARTING": ansiCyan,
	"STOPPING": ansiCyan,
	"STOPPED":  ansiYellow,
	"EXITED":   ansiYellow,
	"BACKOFF":  ansiRed,
	"FATAL":    ansiBoldRed,
}

// validColorMode reports whether mode is a --color value zpctl accepts.
func validColorMode(mode string) bool {
	return mode == "auto" || mode == "always" || mode == "never"
}

// extractColorFlag strips a --color flag from the arguments after the
// verb and returns the mode it names, or mode unchanged if there is
// none. Both spellings the flag package takes before the verb work:
// --color=WHEN and --color WHEN. The last one wins, also over a
// --color given before the verb. No verb has an argument that starts
// with "--color", so nothing legitimate is swallowed.
func extractColorFlag(args []string, mode string) ([]string, string, error) {
	out := make([]string, 0, len(args))
	out = append(out, args[0])
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--color":
			if i+1 == len(args) {
				return nil, "", errors.New("--color needs a value: auto, always or never")
			}
			i++
			mode = args[i]
		case strings.HasPrefix(a, "--color="):
			mode = strings.TrimPrefix(a, "--color=")
		default:
			out = append(out, a)
		}
	}
	return out, mode, nil
}

// colorEnabled decides whether one output stream gets escape codes.
// "always" and "never" are explicit and win over the environment;
// "auto" colours only a terminal, and backs off for NO_COLOR (any
// non-empty value, per no-color.org) and TERM=dumb.
func colorEnabled(mode string, isTerminal bool, getenv func(string) string) bool {
	switch mode {
	case "always":
		return true
	case "never":
		return false
	}
	if !isTerminal {
		return false
	}
	if getenv("NO_COLOR") != "" {
		return false
	}
	return getenv("TERM") != "dumb"
}

// isTerminal reports whether f is a character device. That also holds
// for /dev/null, where escape codes are harmless; pipes and regular
// files, the cases that matter, are not character devices.
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// colorizeStatusLine wraps the state column of a `zpctl status` row in
// its colour. The row is "NAME STATE DETAIL..." with space padding
// between the columns; names cannot contain whitespace, so the state
// is always the second field. Padding stays outside the escape codes
// so the columns keep their alignment. A line of any other shape is
// returned unchanged.
func colorizeStatusLine(line string) string {
	nameEnd := strings.IndexByte(line, ' ')
	if nameEnd <= 0 {
		return line
	}
	start := nameEnd
	for start < len(line) && line[start] == ' ' {
		start++
	}
	end := start
	for end < len(line) && line[end] != ' ' {
		end++
	}
	code, ok := stateColors[line[start:end]]
	if !ok {
		return line
	}
	return line[:start] + code + line[start:end] + ansiReset + line[end:]
}

// colorizeBody colours the response body of one request, picking the
// scheme from the verb. Verbs whose output is machine-readable (pid,
// resolve, `status --json`) or somebody else's bytes (tail) are left
// alone, even with --color=always.
func colorizeBody(args []string, body []string) []string {
	switch args[0] {
	case "status":
		for _, a := range args[1:] {
			if a == "--json" {
				return body
			}
		}
		return mapLines(body, colorizeStatusLine)
	case "cat":
		return colorizeCat(body)
	case "reread", "update", "reload":
		return mapLines(body, colorizeDiffLine)
	}
	return body
}

func mapLines(body []string, f func(string) string) []string {
	out := make([]string, len(body))
	for i, line := range body {
		out[i] = f(line)
	}
	return out
}

// colorizeDiffLine colours one line of a reload diff (`reread`,
// `update`, `reload` without arguments) by its marker: "+ " added,
// "- " removed, "~ " restarted, "! " a service file skipped over an
// error. Only the marker of a +/-/~ line is coloured: those are the
// changes the operator asked for, and an `update` after a global
// [env] edit lists every service. A "! " line is an error and is red
// as a whole, so it is the one line that stands out. Other lines
// ("no changes", the per-service `reload NAME` results, notes) carry
// no marker and stay plain; a service name cannot contain a space, so
// none of them can start with one.
func colorizeDiffLine(line string) string {
	if len(line) < 2 || line[1] != ' ' {
		return line
	}
	switch line[0] {
	case '+':
		return ansiGreen + "+" + ansiReset + line[1:]
	case '-':
		return ansiRed + "-" + ansiReset + line[1:]
	case '~':
		return ansiYellow + "~" + ansiReset + line[1:]
	case '!':
		return ansiRed + line + ansiReset
	}
	return line
}

// colorizeCat colours `zpctl cat` output the way `systemctl cat` does:
// the "# PATH" header the daemon puts above each file stands out, and
// TOML comments are faint.
//
// The first line is always a header. With several files, each further
// header follows the blank separator line and names a file in the same
// directory as the first; that second condition keeps an ordinary
// comment after a blank line from being taken for one.
func colorizeCat(body []string) []string {
	if len(body) == 0 {
		return body
	}
	headerPrefix := body[0]
	if i := strings.LastIndexByte(headerPrefix, '/'); i >= 0 {
		headerPrefix = headerPrefix[:i+1]
	}
	out := make([]string, len(body))
	var sc tomlScanner
	for i, line := range body {
		if i == 0 || (body[i-1] == "" && strings.HasPrefix(line, headerPrefix)) {
			out[i] = ansiBoldBlue + line + ansiReset
			sc = tomlScanner{}
			continue
		}
		if c := sc.commentStart(line); c >= 0 {
			line = line[:c] + ansiFaint + line[c:] + ansiReset
		}
		out[i] = line
	}
	return out
}

// tomlScanner finds comments in a TOML file fed to it line by line.
// It knows just enough of the grammar to not mistake a '#' inside a
// string for a comment, including multi-line strings, whose state it
// carries from one line to the next. It never rejects input: on
// anything it does not understand the worst outcome is a comment
// shown in the wrong shade.
type tomlScanner struct {
	// multiline is the quote character of the multi-line string the
	// scanner is inside ('"' or '\''), or 0 outside of one.
	multiline byte
}

// commentStart returns the index of the '#' that starts a comment on
// this line, or -1 if the line has none.
func (s *tomlScanner) commentStart(line string) int {
	i := 0
	for i < len(line) {
		c := line[i]
		if s.multiline != 0 {
			switch {
			case c == '\\' && s.multiline == '"':
				i += 2 // escaped character, or a line-ending backslash
			case isTripleQuote(line[i:], s.multiline):
				s.multiline = 0
				i += 3
			default:
				i++
			}
			continue
		}
		switch c {
		case '#':
			return i
		case '"', '\'':
			if isTripleQuote(line[i:], c) {
				s.multiline = c
				i += 3
				continue
			}
			// Single-line string: skip to its closing quote. Only
			// basic ("...") strings have backslash escapes.
			i++
			for i < len(line) && line[i] != c {
				if c == '"' && line[i] == '\\' {
					i++
				}
				i++
			}
			i++
		default:
			i++
		}
	}
	return -1
}

func isTripleQuote(s string, q byte) bool {
	return len(s) >= 3 && s[0] == q && s[1] == q && s[2] == q
}

// stderrColor is set once in main, after flag parsing. Errors printed
// before that (flag parse failures) are uncoloured.
var stderrColor bool

// errorf prints a "zpctl: ..." diagnostic to stderr, in red when
// stderr takes colour. stdout and stderr are decided separately:
// `zpctl status | grep` still has a terminal on stderr.
func errorf(format string, a ...any) {
	msg := "zpctl: " + fmt.Sprintf(format, a...)
	if stderrColor {
		msg = ansiRed + msg + ansiReset
	}
	fmt.Fprintln(os.Stderr, msg)
}

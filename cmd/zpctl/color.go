package main

import (
	"fmt"
	"os"
	"strings"
)

// Colour is purely a client-side rendering concern. The daemon formats
// status rows without knowing where the client's stdout points, and
// the wire stays plain text so a piped consumer (and any older or
// newer daemon) sees exactly what it always did.

const (
	ansiReset   = "\x1b[0m"
	ansiRed     = "\x1b[31m"
	ansiBoldRed = "\x1b[1;31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiCyan    = "\x1b[36m"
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

// wantsStatusColor reports whether the response body of this request
// consists of status rows. `status --json` is machine output and is
// never coloured, even with --color=always.
func wantsStatusColor(args []string) bool {
	if args[0] != "status" {
		return false
	}
	for _, a := range args[1:] {
		if a == "--json" {
			return false
		}
	}
	return true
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

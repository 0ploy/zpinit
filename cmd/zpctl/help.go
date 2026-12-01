package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

const helpIntro = "Control the services of a running zpinit. Commands follow supervisorctl naming where possible."

// helpLines returns zpctl's help. The command reference is the one the
// daemon's own `help` verb prints (ctlproto.HelpCommands); zpctl adds
// what only exists on the client side: its options and the supervisord
// target spellings it translates before sending.
func helpLines() []string {
	targets := ctlproto.HelpTargets()
	targets.Entries = append(targets.Entries,
		ctlproto.HelpEntry{Name: "NAME:*, NAME:NAME", Text: "supervisord spellings of NAME."},
		ctlproto.HelpEntry{Name: "NAME:NAME_N", Text: "supervisord spelling of NAME/N."},
	)
	options := ctlproto.HelpSection{Title: "Options", Entries: []ctlproto.HelpEntry{
		{Name: "--socket PATH", Text: "Control socket of the zpinit to talk to. Default: $ZPINIT_SOCKET, else " + defaultSocket + "."},
		{Name: "--color WHEN", Text: "Colour the output: auto (default), always or never. auto means on a terminal only, and not with NO_COLOR set or TERM=dumb. Also accepted after COMMAND."},
		{Name: "--version", Text: "Print the version of zpctl and exit."},
	}}

	sections := ctlproto.HelpCommands()
	sections = append(sections, targets, options, ctlproto.HelpExitCodes())

	lines := []string{"Usage: zpctl [OPTIONS] COMMAND [ARGS...]", ""}
	lines = append(lines, ctlproto.WrapText(helpIntro, ctlproto.HelpWidth)...)
	lines = append(lines, "")
	return append(lines, ctlproto.FormatHelp(sections)...)
}

// printHelp writes the help to w, with bold headings when w takes
// colour.
func printHelp(w io.Writer, color bool) {
	for _, line := range helpLines() {
		if color {
			line = colorizeHelpLine(line)
		}
		fmt.Fprintln(w, line)
	}
}

// colorizeHelpLine makes a section heading bold. Headings are the
// lines that start in the first column and end in a colon; the usage
// line gets its "Usage:" label in bold.
func colorizeHelpLine(line string) string {
	if rest, ok := strings.CutPrefix(line, "Usage:"); ok {
		return ansiBold + "Usage:" + ansiReset + rest
	}
	if line != "" && line[0] != ' ' && strings.HasSuffix(line, ":") {
		return ansiBold + line + ansiReset
	}
	return line
}

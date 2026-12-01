package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

// helpLines returns zpctl's help. The command reference is the one the
// daemon's own `help` verb prints (ctlproto.HelpCommands); zpctl adds
// what only exists on the client side: its options and the supervisord
// target spellings it translates before sending.
func helpLines() []string {
	sections := append(ctlproto.HelpCommands(), ctlproto.HelpSection{
		Title: "Shell",
		Entries: []ctlproto.HelpEntry{
			{Name: "completion bash", Text: "Print the Tab completion script for bash."},
		},
	}, ctlproto.HelpSection{
		Title: "Options",
		Entries: []ctlproto.HelpEntry{
			{Name: "--socket PATH", Text: "Socket path ($ZPINIT_SOCKET, else " + defaultSocket + ")."},
			{Name: "--color WHEN", Text: "Colour output: auto (terminal only), always, never."},
			{Name: "--version", Text: "Print the version and exit."},
		},
	})
	notes := ctlproto.HelpNotes()
	notes[0].Text += " supervisord's NAME:* and NAME:NAME_N work too."

	lines := []string{
		"Usage: zpctl [OPTIONS] COMMAND [ARGS...]",
		"",
		"Control the services of a running zpinit. Verbs follow supervisorctl.",
		"",
	}
	lines = append(lines, ctlproto.FormatHelp(sections)...)
	lines = append(lines, "")
	return append(lines, ctlproto.FormatHelpNotes(notes)...)
}

// printHelp writes the help to w, with bold labels when w takes
// colour.
func printHelp(w io.Writer, color bool) {
	for _, line := range helpLines() {
		if color {
			line = colorizeHelpLine(line)
		}
		fmt.Fprintln(w, line)
	}
}

// colorizeHelpLine makes a label bold: the "Title:" of a section, and
// the "Usage:" / "Targets:" / "Exit codes:" that opens a line of
// prose. A label is letters and spaces, starts in the first column and
// ends at the first colon; entries and continuation lines are indented
// and the intro sentence has no colon, so none of them match.
func colorizeHelpLine(line string) string {
	label, rest, ok := strings.Cut(line, ":")
	if !ok || label == "" || (rest != "" && rest[0] != ' ') {
		return line
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !isLetter && (c != ' ' || i == 0) {
			return line
		}
	}
	return ansiBold + label + ":" + ansiReset + rest
}

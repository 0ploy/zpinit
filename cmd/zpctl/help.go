package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

// helpSections returns the command reference the daemon's own `help`
// verb prints (ctlproto.HelpCommands) plus what only exists on the
// client side: the completion command and zpctl's options.
func helpSections() []ctlproto.HelpSection {
	return append(ctlproto.HelpCommands(), ctlproto.HelpSection{
		Title: "Shell",
		Entries: []ctlproto.HelpEntry{
			{Name: "completion bash", Text: "Print the Tab completion script for bash."},
		},
	}, ctlproto.HelpSection{
		Title: optionsTitle,
		Entries: []ctlproto.HelpEntry{
			{Name: "--socket PATH", Text: "Socket path ($ZPINIT_SOCKET, else " + defaultSocket + ")."},
			{Name: "--color WHEN", Text: "Colour output: auto (terminal only), always, never."},
			{Name: "--version", Text: "Print the version and exit."},
		},
	})
}

// optionsTitle names the one section whose entries are not commands.
const optionsTitle = "Options"

// helpLines returns zpctl's help: the sections, and the notes with the
// supervisord target spellings zpctl translates before sending.
func helpLines() []string {
	sections := helpSections()
	notes := ctlproto.HelpNotes()
	notes[0].Text += " supervisord's NAME:* and NAME:NAME_N work too."

	lines := []string{
		"Usage: zpctl [OPTIONS] [COMMAND [ARGS...]]",
		"",
		"Control a running zpinit. Verbs follow supervisorctl. Without COMMAND: a prompt.",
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

// wantsCommandHelp reports whether the arguments after a command ask
// for help. The daemon knows no such flag and would take it for a
// service name: `zpctl stop --help` answered "unknown service: --help".
func wantsCommandHelp(args []string) bool {
	for _, a := range args {
		if a == "--help" || a == "-h" {
			return true
		}
	}
	return false
}

// commandHelpLines returns the help for one command: a usage line and
// the description for each of its entries (reload has two), taken
// from the same table as the full help. nil for an unknown command.
func commandHelpLines(cmd string) []string {
	var lines []string
	for _, s := range helpSections() {
		if s.Title == optionsTitle {
			continue
		}
		for _, e := range s.Entries {
			if name, _, _ := strings.Cut(e.Name, " "); name != cmd {
				continue
			}
			lines = append(lines, "Usage: zpctl "+e.Name, "  "+e.Text)
		}
	}
	if lines == nil {
		return nil
	}
	return append(lines, "", "Run 'zpctl help' for all commands and options.")
}

// printCommandHelp writes the help for one command to w, or the whole
// help when zpctl does not know the command.
func printCommandHelp(w io.Writer, color bool, cmd string) {
	lines := commandHelpLines(cmd)
	if lines == nil {
		printHelp(w, color)
		return
	}
	for _, line := range lines {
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

package ctlproto

import (
	"strconv"
	"strings"
)

// The command reference lives here, next to the protocol it describes,
// because two programs print it: zpctl (locally, so `zpctl help` works
// without a running daemon) and the daemon's own `help` verb. Each
// used to carry a hand-aligned copy and the two drifted apart. Now
// both render the same sections through FormatHelp, which also owns
// the layout, so an entry cannot be misaligned or wrapped differently
// from its neighbours.

// HelpEntry is one row of help: a name in the left column and its
// description in the right.
type HelpEntry struct {
	// Name is the left column: a command synopsis, a flag, a target
	// form or an exit code. It must fit the column (see helpTextCol);
	// TestHelpLayout enforces that.
	Name string
	// Text is the description. FormatHelp wraps it.
	Text string
	// Flags are rendered as indented rows below the entry.
	Flags []HelpEntry
}

// HelpSection is a titled group of entries.
type HelpSection struct {
	Title   string
	Entries []HelpEntry
}

const (
	// HelpWidth is the widest line FormatHelp produces.
	HelpWidth = 80
	// helpTextCol is the column the description starts in.
	helpTextCol = 26

	helpEntryIndent = "  "
	helpFlagIndent  = "      "
)

const helpWaitText = "Block until RUNNING and the [ready] probe has passed."

// HelpCommands returns the control verbs, grouped by what an operator
// is trying to do. A new verb in the daemon's dispatch gets its entry
// here.
func HelpCommands() []HelpSection {
	return []HelpSection{
		{Title: "Services", Entries: []HelpEntry{
			{Name: "start NAME[/N]...", Text: "Start services.",
				Flags: []HelpEntry{{Name: "--wait", Text: helpWaitText}}},
			{Name: "stop NAME[/N]...", Text: "Stop services. The container stays up, even with all."},
			{Name: "restart NAME[/N]...", Text: "Stop, then start services.",
				Flags: []HelpEntry{{Name: "--wait", Text: helpWaitText}}},
			{Name: "reload NAME[/N]...", Text: "Reload in place via reload_signal or reload_command; restart if neither is set."},
			{Name: "signal NAME[/N] SIGNAL", Text: "Send a signal to a service's process group, e.g. HUP."},
		}},
		{Title: "Inspect", Entries: []HelpEntry{
			{Name: "status [NAME[/N]...]", Text: "Show the state of all services, or of the named ones.",
				Flags: []HelpEntry{
					{Name: "--verbose", Text: "Add RSS, CPU time, open files, spawns and last exit."},
					{Name: "--json", Text: "Print one JSON object per line instead."},
				}},
			{Name: "ready [NAME[/N]...]", Text: "Exit 0 if all services, or the named ones, are RUNNING and their [ready] probes have passed."},
			{Name: "pid [NAME[/N]]", Text: "Print the PID of zpinit, or of one service replica."},
			{Name: "tail NAME[/N]", Text: "Print the last 8 KB of a service's stdout log file.",
				Flags: []HelpEntry{{Name: "-f, --follow", Text: "Keep printing new lines until Ctrl-C."}}},
			{Name: "cat NAME...", Text: "Print a service's config file as it is on disk."},
			{Name: "resolve NAME", Text: "Print the config file path and enabled state as JSON."},
		}},
		{Title: "Configuration", Entries: []HelpEntry{
			{Name: "reread", Text: "Show what update would change. Changes nothing."},
			{Name: "update [NAME...]", Text: "Apply config changes, like SIGHUP. With NAME: only those services, without a changed global [env]."},
			{Name: "reload", Text: "Without arguments: the same as update."},
		}},
		{Title: "Supervisor", Entries: []HelpEntry{
			{Name: "shutdown", Text: "Stop every service and exit. Ends the container."},
			{Name: "help", Text: "Show this help."},
		}},
	}
}

// HelpTargets returns the native target forms. zpctl appends the
// supervisord spellings it translates client-side; the daemon never
// sees those.
func HelpTargets() HelpSection {
	return HelpSection{Title: "Targets", Entries: []HelpEntry{
		{Name: "NAME", Text: "A service. If it has replicas, all of them."},
		{Name: "NAME/N", Text: "Replica N of a service, counting from 0."},
		{Name: "all", Text: "Every service. For start, stop, restart, reload, status and ready."},
	}}
}

// HelpExitCodes returns the response codes, which zpctl uses as its
// exit status.
func HelpExitCodes() HelpSection {
	return HelpSection{Title: "Exit codes", Entries: []HelpEntry{
		{Name: strconv.Itoa(CodeOK), Text: "Success."},
		{Name: strconv.Itoa(CodeFailed), Text: "The operation failed."},
		{Name: strconv.Itoa(CodeUnreachable), Text: "zpinit is not reachable."},
		{Name: strconv.Itoa(CodeUnknownService), Text: "Unknown service."},
	}}
}

// FormatHelp renders sections as lines of at most HelpWidth columns:
// a "Title:" line per section, entries in two columns, a blank line
// between sections. Every description starts in the same column and
// wraps within it.
func FormatHelp(sections []HelpSection) []string {
	var out []string
	for i, s := range sections {
		if i > 0 {
			out = append(out, "")
		}
		out = append(out, s.Title+":")
		for _, e := range s.Entries {
			out = appendHelpRow(out, helpEntryIndent+e.Name, e.Text)
			for _, f := range e.Flags {
				out = appendHelpRow(out, helpFlagIndent+f.Name, f.Text)
			}
		}
	}
	return out
}

// appendHelpRow appends one two-column row. A name too wide for its
// column gets a line of its own rather than pushing the description
// out of alignment; the shipped entries never need that.
func appendHelpRow(out []string, name, text string) []string {
	lines := WrapText(text, HelpWidth-helpTextCol)
	pad := strings.Repeat(" ", helpTextCol)
	if len(name) > helpTextCol-2 {
		out = append(out, name)
	} else if len(lines) > 0 {
		out = append(out, name+pad[len(name):]+lines[0])
		lines = lines[1:]
	} else {
		out = append(out, name)
	}
	for _, l := range lines {
		out = append(out, pad+l)
	}
	return out
}

// WrapText splits text into lines of at most width bytes, breaking at
// spaces. A single word longer than width is kept whole.
func WrapText(text string, width int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		switch {
		case line == "":
			line = word
		case len(line)+1+len(word) <= width:
			line += " " + word
		default:
			lines = append(lines, line)
			line = word
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

package ctlproto

import (
	"fmt"
	"strings"
)

// The command reference lives here, next to the protocol it describes,
// because two programs print it: zpctl (locally, so `zpctl help` works
// without a running daemon) and the daemon's own `help` verb. Each
// used to carry a hand-aligned copy and the two drifted apart. Now
// both render the same sections through FormatHelp, which also owns
// the layout, so an entry cannot be misaligned.
//
// The help is a reminder, not the manual: one line per command, and
// TestHelpLayout fails on an entry that needs two. Anything that does
// not fit belongs in the README.

// HelpEntry is one row of help: a name in the left column and its
// description in the right.
type HelpEntry struct {
	// Name is the left column: a command synopsis or an option.
	Name string
	// Text is the description. It has to fit the rest of the line.
	Text string
}

// HelpSection is a titled group of entries.
type HelpSection struct {
	Title   string
	Entries []HelpEntry
}

// HelpNote is a labelled sentence below the sections, for reference
// material that reads better as prose than as a table.
type HelpNote struct {
	Label string
	Text  string
}

const (
	// HelpWidth is the widest line the help contains.
	HelpWidth = 80
	// helpTextCol is the column the description starts in.
	helpTextCol = 26

	helpEntryIndent = "  "
)

// HelpCommands returns the control verbs, grouped by what an operator
// is trying to do. A new verb in the daemon's dispatch gets its entry
// here.
func HelpCommands() []HelpSection {
	return []HelpSection{
		{Title: "Services", Entries: []HelpEntry{
			{Name: "start NAME[/N]...", Text: "Start services. --wait blocks until ready."},
			{Name: "stop NAME[/N]...", Text: "Stop services and wait. --no-wait returns at once."},
			{Name: "restart NAME[/N]...", Text: "Stop, then start. --wait blocks until ready."},
			{Name: "reload NAME[/N]...", Text: "Run reload_signal or reload_command, else restart."},
			{Name: "signal NAME[/N] SIGNAL", Text: "Send a signal to the process group, e.g. HUP."},
		}},
		{Title: "Inspect", Entries: []HelpEntry{
			{Name: "status [NAME[/N]...]", Text: "Show states. --verbose: RSS/CPU/fds. --json: NDJSON."},
			{Name: "ready [NAME[/N]...]", Text: "Exit 0 if services are RUNNING and [ready] passed."},
			{Name: "pid [NAME[/N]]", Text: "Print the PID of zpinit, or of a service replica."},
			{Name: "tail NAME[/N]", Text: "Print the last 8 KB of the log file. -f to follow."},
			{Name: "cat NAME...", Text: "Print the service's config file, as on disk."},
			{Name: "resolve NAME", Text: "Print config file path and enabled state (JSON)."},
		}},
		{Title: "Configuration", Entries: []HelpEntry{
			{Name: "reread", Text: "Show what update would change (dry run)."},
			{Name: "update [NAME...]", Text: "Apply config changes (= SIGHUP), or just for NAME."},
			{Name: "reload", Text: "Without NAME: same as update."},
		}},
		{Title: "Supervisor", Entries: []HelpEntry{
			{Name: "shutdown", Text: "Stop every service and exit. Ends the container."},
			{Name: "upgrade [PATH]", Text: "Switch zpinit to the binary on disk, in place."},
			{Name: "help", Text: "Show this help."},
		}},
	}
}

// HelpNotes returns the notes on target syntax and response codes.
// zpctl extends the first one with the supervisord spellings it
// translates client-side; the daemon never sees those.
func HelpNotes() []HelpNote {
	return []HelpNote{
		{Label: "Targets", Text: "NAME is a service (all its replicas), NAME/N one replica, 'all' every service."},
		{Label: "Exit codes", Text: fmt.Sprintf("%d ok, %d failed, %d zpinit unreachable, %d unknown service.",
			CodeOK, CodeFailed, CodeUnreachable, CodeUnknownService)},
	}
}

// FormatHelp renders sections: a "Title:" line each, entries in two
// columns with every description starting in the same column, a blank
// line between sections.
func FormatHelp(sections []HelpSection) []string {
	var out []string
	for i, s := range sections {
		if i > 0 {
			out = append(out, "")
		}
		out = append(out, s.Title+":")
		for _, e := range s.Entries {
			name := helpEntryIndent + e.Name
			pad := "  "
			if len(name) < helpTextCol {
				pad = strings.Repeat(" ", helpTextCol-len(name))
			}
			out = append(out, name+pad+e.Text)
		}
	}
	return out
}

// FormatHelpNotes renders notes as "Label: text", wrapped to HelpWidth
// with continuation lines indented, so a label is always the only
// thing that starts in the first column.
func FormatHelpNotes(notes []HelpNote) []string {
	var out []string
	for _, n := range notes {
		lines := WrapText(n.Label+": "+n.Text, HelpWidth-len(helpEntryIndent))
		for i, l := range lines {
			if i > 0 {
				l = helpEntryIndent + l
			}
			out = append(out, l)
		}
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

package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

func TestHelpLines(t *testing.T) {
	lines := helpLines()
	if lines[0] != "Usage: zpctl [OPTIONS] [COMMAND [ARGS...]]" {
		t.Errorf("first line = %q, want the usage line", lines[0])
	}
	text := strings.Join(lines, "\n")

	// Sections in reading order: what to run, then the reference
	// material.
	pos := -1
	for _, title := range []string{"Services:\n", "Inspect:\n", "Configuration:\n", "Supervisor:\n", "Shell:\n", "Options:\n", "Targets: ", "Exit codes: "} {
		i := strings.Index(text, "\n"+title)
		if i < 0 {
			t.Errorf("section %q missing", title)
			continue
		}
		if i < pos {
			t.Errorf("section %q is out of order", title)
		}
		pos = i
	}

	// What only the client knows must be in its help.
	for _, want := range []string{"--socket PATH", defaultSocket, "$ZPINIT_SOCKET", "--color WHEN", "--version", "NAME:NAME_N", "completion bash"} {
		if !strings.Contains(text, want) {
			t.Errorf("help does not mention %q", want)
		}
	}

	for _, line := range lines {
		if len(line) > ctlproto.HelpWidth {
			t.Errorf("line is %d columns, limit %d: %q", len(line), ctlproto.HelpWidth, line)
		}
		if line != strings.TrimRight(line, " ") {
			t.Errorf("trailing space: %q", line)
		}
	}

	// The help has to fit a terminal window without scrolling. It was
	// 44 lines before it was grouped; do not let it grow back.
	if len(lines) > 40 {
		t.Errorf("help is %d lines, limit 40", len(lines))
	}
}

func TestColorizeHelpLine(t *testing.T) {
	cases := []struct{ line, want string }{
		{"Usage: zpctl [OPTIONS] [COMMAND [ARGS...]]", ansiBold + "Usage:" + ansiReset + " zpctl [OPTIONS] [COMMAND [ARGS...]]"},
		{"Services:", ansiBold + "Services:" + ansiReset},
		{"Exit codes: 0 ok, 1 failed", ansiBold + "Exit codes:" + ansiReset + " 0 ok, 1 failed"},
		{"Targets: NAME is a service", ansiBold + "Targets:" + ansiReset + " NAME is a service"},
		{"  start NAME[/N]...       Start services.", "  start NAME[/N]...       Start services."},
		{"  reload                  Without NAME: same as update.", "  reload                  Without NAME: same as update."},
		// Continuation lines of a note are indented, even when they
		// contain a colon.
		{"  service. supervisord's NAME:* and NAME:NAME_N work too.", "  service. supervisord's NAME:* and NAME:NAME_N work too."},
		{"Control a running zpinit. Without COMMAND: a prompt.", "Control a running zpinit. Without COMMAND: a prompt."},
		{"NAME:* is not a label", "NAME:* is not a label"},
		{"", ""},
	}
	for _, c := range cases {
		if got := colorizeHelpLine(c.line); got != c.want {
			t.Errorf("colorizeHelpLine(%q) = %q, want %q", c.line, got, c.want)
		}
	}
}

func TestPrintHelp(t *testing.T) {
	var plain, colored bytes.Buffer
	printHelp(&plain, false)
	printHelp(&colored, true)

	if strings.Contains(plain.String(), "\x1b") {
		t.Error("uncoloured help contains escape codes")
	}
	if plain.String() != strings.Join(helpLines(), "\n")+"\n" {
		t.Error("uncoloured help differs from helpLines")
	}
	// Colour only wraps: stripping it gives the plain text back.
	stripped := strings.NewReplacer(ansiBold, "", ansiReset, "").Replace(colored.String())
	if stripped != plain.String() {
		t.Error("coloured help differs from the plain one beyond escape codes")
	}
	// Usage, six sections, two notes.
	if got, want := strings.Count(colored.String(), ansiBold), 9; got != want {
		t.Errorf("%d bold spans, want %d", got, want)
	}
}

func TestWantsCommandHelp(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"--help"}, true},
		{[]string{"mysql", "--help"}, true},
		{[]string{"-h"}, true},
		{[]string{"mysql"}, false},
		{[]string{"-f", "mysql"}, false},
		{nil, false},
	}
	for _, c := range cases {
		if got := wantsCommandHelp(c.args); got != c.want {
			t.Errorf("wantsCommandHelp(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}

func TestCommandHelpLines(t *testing.T) {
	got := strings.Join(commandHelpLines("stop"), "\n")
	want := "Usage: zpctl stop NAME[/N]...\n" +
		"  Stop services and wait. --no-wait returns at once.\n" +
		"\n" +
		"Run 'zpctl help' for all commands and options."
	if got != want {
		t.Errorf("help for stop:\n%s\nwant:\n%s", got, want)
	}

	// reload has two entries, with and without NAME; both are shown.
	if n := strings.Count(strings.Join(commandHelpLines("reload"), "\n"), "Usage: zpctl reload"); n != 2 {
		t.Errorf("help for reload has %d usage lines, want 2", n)
	}
	// The client-side command is covered too.
	if commandHelpLines("completion") == nil {
		t.Error("no help for completion")
	}
	// An option is not a command, and neither is a typo.
	for _, cmd := range []string{"--socket", "stpo", ""} {
		if lines := commandHelpLines(cmd); lines != nil {
			t.Errorf("commandHelpLines(%q) = %q, want nil", cmd, lines)
		}
	}

	// Every command of the full help answers --help with its own lines.
	for _, s := range helpSections() {
		if s.Title == optionsTitle {
			continue
		}
		for _, e := range s.Entries {
			cmd, _, _ := strings.Cut(e.Name, " ")
			if commandHelpLines(cmd) == nil {
				t.Errorf("%s: no help", cmd)
			}
			for _, line := range commandHelpLines(cmd) {
				if len(line) > ctlproto.HelpWidth {
					t.Errorf("%s: line is %d columns, limit %d: %q", cmd, len(line), ctlproto.HelpWidth, line)
				}
			}
		}
	}
}

func TestPrintCommandHelp(t *testing.T) {
	var known, unknown, full bytes.Buffer
	printCommandHelp(&known, true, "stop")
	if !strings.HasPrefix(known.String(), ansiBold+"Usage:"+ansiReset+" zpctl stop ") {
		t.Errorf("coloured help for stop starts with %q", known.String())
	}
	// An unknown command gets the whole help instead of nothing.
	printCommandHelp(&unknown, false, "stpo")
	printHelp(&full, false)
	if unknown.String() != full.String() {
		t.Error("help for an unknown command is not the full help")
	}
}

package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

func TestHelpLines(t *testing.T) {
	lines := helpLines()
	if lines[0] != "Usage: zpctl [OPTIONS] COMMAND [ARGS...]" {
		t.Errorf("first line = %q, want the usage line", lines[0])
	}
	text := strings.Join(lines, "\n")

	// Sections in reading order: what to run, how to name things,
	// then the reference material.
	pos := -1
	for _, title := range []string{"Services:", "Inspect:", "Configuration:", "Supervisor:", "Targets:", "Options:", "Exit codes:"} {
		i := strings.Index(text, "\n"+title+"\n")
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
	for _, want := range []string{"--socket PATH", defaultSocket, "$ZPINIT_SOCKET", "--color WHEN", "NO_COLOR", "--version", "NAME:NAME_N"} {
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
}

func TestColorizeHelpLine(t *testing.T) {
	cases := []struct{ line, want string }{
		{"Usage: zpctl [OPTIONS] COMMAND [ARGS...]", ansiBold + "Usage:" + ansiReset + " zpctl [OPTIONS] COMMAND [ARGS...]"},
		{"Services:", ansiBold + "Services:" + ansiReset},
		{"Exit codes:", ansiBold + "Exit codes:" + ansiReset},
		{"  start NAME[/N]...       Start services.", "  start NAME[/N]...       Start services."},
		// A wrapped description may end in a colon; it is indented.
		{"                          With NAME:", "                          With NAME:"},
		{"where possible.", "where possible."},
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
	// One bold span per section heading, plus the usage label.
	if got, want := strings.Count(colored.String(), ansiBold), 8; got != want {
		t.Errorf("%d bold spans, want %d", got, want)
	}
}

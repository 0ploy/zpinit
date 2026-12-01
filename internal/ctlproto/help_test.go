package ctlproto

import (
	"strings"
	"testing"
)

// The point of rendering help from data is a uniform, short layout:
// one line per command. This fails when a new entry is too wide for
// the name column or its description does not fit the rest of the
// line. Shorten the text; the long form belongs in the README.
func TestHelpLayout(t *testing.T) {
	for _, s := range HelpCommands() {
		if s.Title == "" || len(s.Entries) == 0 {
			t.Errorf("section %q: needs a title and at least one entry", s.Title)
		}
		for _, e := range s.Entries {
			if n := len(helpEntryIndent + e.Name); n > helpTextCol-2 {
				t.Errorf("%q is %d columns wide with its indent, the name column holds %d", e.Name, n, helpTextCol-2)
			}
			if e.Text == "" || len(e.Text) > HelpWidth-helpTextCol {
				t.Errorf("%q: description is %d columns, want 1..%d: %q", e.Name, len(e.Text), HelpWidth-helpTextCol, e.Text)
			}
		}
	}

	lines := append(FormatHelp(HelpCommands()), FormatHelpNotes(HelpNotes())...)
	for _, line := range lines {
		if len(line) > HelpWidth {
			t.Errorf("line is %d columns, limit %d: %q", len(line), HelpWidth, line)
		}
		if line != strings.TrimRight(line, " ") {
			t.Errorf("trailing space: %q", line)
		}
		if strings.ContainsAny(line, "\t\r\n") {
			t.Errorf("control character in %q", line)
		}
	}
}

func TestFormatHelp(t *testing.T) {
	got := FormatHelp([]HelpSection{
		{Title: "One", Entries: []HelpEntry{
			{Name: "short", Text: "Short text."},
			{Name: "exactly-fills-the-col", Text: "Still aligned."},
		}},
		{Title: "Two", Entries: []HelpEntry{
			{Name: "a-name-that-is-wider-than-its-column", Text: "Two spaces."},
		}},
	})
	want := []string{
		"One:",
		"  short                   Short text.",
		"  exactly-fills-the-col   Still aligned.",
		"",
		"Two:",
		"  a-name-that-is-wider-than-its-column  Two spaces.",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Continuation lines are indented, so only a label starts in the
// first column. zpctl relies on that to find the labels it makes bold.
func TestFormatHelpNotes(t *testing.T) {
	got := FormatHelpNotes([]HelpNote{
		{Label: "Long", Text: strings.TrimSpace(strings.Repeat("word ", 20))},
		{Label: "Short", Text: "fits."},
	})
	want := []string{
		"Long: word word word word word word word word word word word word word word",
		"  word word word word word word",
		"Short: fits.",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The exit codes are generated from the constants, so the numbers in
// the help cannot drift from the ones zpctl exits with.
func TestHelpNotesExitCodes(t *testing.T) {
	notes := HelpNotes()
	last := notes[len(notes)-1]
	if last.Label != "Exit codes" || last.Text != "0 ok, 1 failed, 2 zpinit unreachable, 3 unknown service." {
		t.Errorf("exit code note = %+v", last)
	}
}

func TestWrapText(t *testing.T) {
	cases := []struct {
		text  string
		width int
		want  []string
	}{
		{"", 10, nil},
		{"one", 10, []string{"one"}},
		{"exactly 10", 10, []string{"exactly 10"}},
		{"one two three", 7, []string{"one two", "three"}},
		{"  spaces   collapse  ", 20, []string{"spaces collapse"}},
		{"a-very-long-word stays whole", 5, []string{"a-very-long-word", "stays", "whole"}},
	}
	for _, c := range cases {
		got := WrapText(c.text, c.width)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("WrapText(%q, %d) = %q, want %q", c.text, c.width, got, c.want)
		}
	}
}

package ctlproto

import (
	"strings"
	"testing"
)

func allHelpSections() []HelpSection {
	return append(HelpCommands(), HelpTargets(), HelpExitCodes())
}

// The point of rendering help from data is a uniform layout. This
// fails when a new entry is too wide for the name column (its
// description would start on a line of its own) or leaves an empty
// description.
func TestHelpLayout(t *testing.T) {
	for _, s := range allHelpSections() {
		if s.Title == "" || len(s.Entries) == 0 {
			t.Errorf("section %q: needs a title and at least one entry", s.Title)
		}
		for _, e := range s.Entries {
			check := func(name, text string) {
				if len(name) > helpTextCol-2 {
					t.Errorf("%q is %d columns wide, the name column holds %d", name, len(name), helpTextCol-2)
				}
				if strings.TrimSpace(text) == "" {
					t.Errorf("%q has no description", name)
				}
			}
			check(helpEntryIndent+e.Name, e.Text)
			for _, f := range e.Flags {
				check(helpFlagIndent+f.Name, f.Text)
			}
		}
	}

	for _, line := range FormatHelp(allHelpSections()) {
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

// Every description, first line or continuation, starts in the same
// column.
func TestFormatHelpAlignsDescriptions(t *testing.T) {
	got := FormatHelp([]HelpSection{
		{Title: "One", Entries: []HelpEntry{
			{Name: "short", Text: "Short text.",
				Flags: []HelpEntry{{Name: "--flag", Text: "Flag text."}}},
			{Name: "wraps", Text: strings.Repeat("word ", 20)},
		}},
		{Title: "Two", Entries: []HelpEntry{
			{Name: "a-name-that-is-wider-than-its-column", Text: "Own line."},
		}},
	})
	want := []string{
		"One:",
		"  short                   Short text.",
		"      --flag              Flag text.",
		"  wraps                   word word word word word word word word word word word",
		"                          word word word word word word word word word",
		"",
		"Two:",
		"  a-name-that-is-wider-than-its-column",
		"                          Own line.",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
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

// The exit code rows are generated from the constants, so the numbers
// in the help cannot drift from the ones zpctl exits with.
func TestHelpExitCodesMatchConstants(t *testing.T) {
	got := strings.Join(FormatHelp([]HelpSection{HelpExitCodes()}), "\n")
	want := strings.Join([]string{
		"Exit codes:",
		"  0                       Success.",
		"  1                       The operation failed.",
		"  2                       zpinit is not reachable.",
		"  3                       Unknown service.",
	}, "\n")
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

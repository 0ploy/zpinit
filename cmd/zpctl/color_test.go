package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestColorEnabled(t *testing.T) {
	env := func(kv map[string]string) func(string) string {
		return func(k string) string { return kv[k] }
	}
	cases := []struct {
		name string
		mode string
		tty  bool
		env  map[string]string
		want bool
	}{
		{"auto on a terminal", "auto", true, nil, true},
		{"auto when piped", "auto", false, nil, false},
		{"auto with NO_COLOR", "auto", true, map[string]string{"NO_COLOR": "1"}, false},
		{"auto with empty NO_COLOR", "auto", true, map[string]string{"NO_COLOR": ""}, true},
		{"auto with TERM=dumb", "auto", true, map[string]string{"TERM": "dumb"}, false},
		{"always when piped", "always", false, nil, true},
		{"always beats NO_COLOR", "always", false, map[string]string{"NO_COLOR": "1"}, true},
		{"never on a terminal", "never", true, nil, false},
	}
	for _, c := range cases {
		if got := colorEnabled(c.mode, c.tty, env(c.env)); got != c.want {
			t.Errorf("%s: colorEnabled = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestValidColorMode(t *testing.T) {
	for _, m := range []string{"auto", "always", "never"} {
		if !validColorMode(m) {
			t.Errorf("validColorMode(%q) = false, want true", m)
		}
	}
	for _, m := range []string{"", "yes", "Always", "true"} {
		if validColorMode(m) {
			t.Errorf("validColorMode(%q) = true, want false", m)
		}
	}
}

// A pipe and a regular file are the two redirections that must never
// receive escape codes under --color=auto.
func TestIsTerminalRejectsPipeAndFile(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if isTerminal(w) {
		t.Error("a pipe was detected as a terminal")
	}

	f, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f) {
		t.Error("a regular file was detected as a terminal")
	}
}

func TestColorizeStatusLine(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{
			"running row",
			"api                              RUNNING   pid 42, uptime 0:01:00",
			"api                              " + ansiGreen + "RUNNING" + ansiReset + "   pid 42, uptime 0:01:00",
		},
		{
			"replica with verbose extras",
			"worker/3                         FATAL     Exited too quickly rss=1.0MiB spawns=4",
			"worker/3                         " + ansiBoldRed + "FATAL" + ansiReset + "     Exited too quickly rss=1.0MiB spawns=4",
		},
		{
			// %-32s stops padding once the name is longer than the column.
			"name wider than its column",
			"a-service-name-longer-than-thirty-two-chars BACKOFF   backoff (crashes 2)",
			"a-service-name-longer-than-thirty-two-chars " + ansiRed + "BACKOFF" + ansiReset + "   backoff (crashes 2)",
		},
		{
			"state with empty detail",
			"job                              EXITED    ",
			"job                              " + ansiYellow + "EXITED" + ansiReset + "    ",
		},
		{"unknown state", "api                              UNKNOWN   ", "api                              UNKNOWN   "},
		{"state word in the name column only", "RUNNING", "RUNNING"},
		{"state word in the detail only", "api something RUNNING", "api something RUNNING"},
		{"empty line", "", ""},
		{"leading space", " RUNNING x", " RUNNING x"},
	}
	for _, c := range cases {
		if got := colorizeStatusLine(c.line); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

// Stripping the escape codes must give back the daemon's row byte for
// byte, so the columns stay aligned on screen.
func TestColorizeStatusLineKeepsAlignment(t *testing.T) {
	for state, code := range stateColors {
		line := "svc                              " + state + strings.Repeat(" ", 10-len(state)) + "detail"
		got := colorizeStatusLine(line)
		if !strings.Contains(got, code+state+ansiReset) {
			t.Errorf("%s: state not wrapped in its colour: %q", state, got)
		}
		stripped := strings.NewReplacer(code, "", ansiReset, "").Replace(got)
		if stripped != line {
			t.Errorf("%s: stripped output %q differs from input %q", state, stripped, line)
		}
	}
}

func TestWantsStatusColor(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"status"}, true},
		{[]string{"status", "--verbose", "api"}, true},
		{[]string{"status", "--json"}, false},
		{[]string{"status", "api", "--json"}, false},
		{[]string{"tail", "api"}, false},
		{[]string{"cat", "api"}, false},
		{[]string{"reread"}, false},
	}
	for _, c := range cases {
		if got := wantsStatusColor(c.args); got != c.want {
			t.Errorf("wantsStatusColor(%v) = %v, want %v", c.args, got, c.want)
		}
	}
}

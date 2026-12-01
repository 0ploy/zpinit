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

func TestExtractColorFlag(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantArgs []string
		wantMode string
		wantErr  bool
	}{
		{"no flag keeps the mode", []string{"status", "api"}, []string{"status", "api"}, "never", false},
		{"equals form", []string{"status", "--color=always"}, []string{"status"}, "always", false},
		{"separate value", []string{"status", "--color", "always", "api"}, []string{"status", "api"}, "always", false},
		{"between other arguments", []string{"status", "--verbose", "--color=auto", "api"}, []string{"status", "--verbose", "api"}, "auto", false},
		{"last one wins", []string{"cat", "--color=always", "api", "--color=auto"}, []string{"cat", "api"}, "auto", false},
		{"invalid value is passed on for validation", []string{"status", "--color=pink"}, []string{"status"}, "pink", false},
		{"missing value", []string{"status", "--color"}, nil, "", true},
		{"similar flag is left alone", []string{"status", "--colorful"}, []string{"status", "--colorful"}, "never", false},
	}
	for _, c := range cases {
		args, mode, err := extractColorFlag(c.args, "never")
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
			continue
		}
		if err != nil {
			continue
		}
		if strings.Join(args, " ") != strings.Join(c.wantArgs, " ") || mode != c.wantMode {
			t.Errorf("%s: got %v, %q; want %v, %q", c.name, args, mode, c.wantArgs, c.wantMode)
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

func TestColorizeDiffLine(t *testing.T) {
	cases := []struct{ line, want string }{
		{"+ api (will start)", ansiGreen + "+" + ansiReset + " api (will start)"},
		{"- worker/1 (stopped)", ansiRed + "-" + ansiReset + " worker/1 (stopped)"},
		{"~ web (restarted) [4 replicas]", ansiYellow + "~" + ansiReset + " web (restarted) [4 replicas]"},
		{"! 10_web.toml: skipped (bad key)", ansiRed + "! 10_web.toml: skipped (bad key)" + ansiReset},
		{"no changes", "no changes"},
		{"api: reloaded", "api: reloaded"},
		{"-: reloaded", "-: reloaded"}, // a service may be named "-"
		{"note: global [env] changed", "note: global [env] changed"},
		{"+", "+"},
		{"", ""},
	}
	for _, c := range cases {
		if got := colorizeDiffLine(c.line); got != c.want {
			t.Errorf("colorizeDiffLine(%q) = %q, want %q", c.line, got, c.want)
		}
	}
}

func TestTOMLScannerCommentStart(t *testing.T) {
	cases := []struct {
		name string
		line string
		want int
	}{
		{"full-line comment", "# note", 0},
		{"indented comment", "  # note", 2},
		{"trailing comment", `restart = "always" # note`, 19},
		{"no comment", `command = ["sleep", "1"]`, -1},
		{"hash in basic string", `command = ["echo", "# no"]`, -1},
		{"hash in literal string", `pattern = '#[a-z]+'`, -1},
		{"hash in string, then comment", `x = "a#b" # note`, 10},
		{"escaped quote in basic string", `x = "a\"#b" # note`, 12},
		{"backslash is literal in a literal string", `x = 'a\' # note`, 9},
		{"empty string, then comment", `x = "" # note`, 7},
		{"unterminated string", `x = "a # b`, -1},
		{"one-line multi-line string", `x = """a # b""" # note`, 16},
		{"empty line", "", -1},
	}
	for _, c := range cases {
		var sc tomlScanner
		if got := sc.commentStart(c.line); got != c.want {
			t.Errorf("%s: commentStart(%q) = %d, want %d", c.name, c.line, got, c.want)
		}
	}
}

// A '#' on a continuation line of a multi-line string is content, and
// the scanner has to be back in comment-finding mode once it closes.
func TestTOMLScannerMultilineStrings(t *testing.T) {
	for _, q := range []string{`"""`, `'''`} {
		var sc tomlScanner
		lines := []struct {
			line string
			want int
		}{
			{"script = " + q, -1},
			{"# not a comment", -1},
			{"echo hi # still not" + q + " # comment", 23},
			{"# comment again", 0},
		}
		for _, l := range lines {
			if got := sc.commentStart(l.line); got != l.want {
				t.Errorf("%s: commentStart(%q) = %d, want %d", q, l.line, got, l.want)
			}
		}
	}

	// A line-ending backslash inside a basic multi-line string must
	// not run the scanner past the end of the line.
	var sc tomlScanner
	for _, line := range []string{`x = """a \`, `  b"""`, `# comment`} {
		sc.commentStart(line)
	}
	if sc.multiline != 0 {
		t.Error("scanner still inside the multi-line string after it closed")
	}
}

func TestColorizeCat(t *testing.T) {
	header := func(s string) string { return ansiBoldBlue + s + ansiReset }
	faint := func(s string) string { return ansiFaint + s + ansiReset }

	body := []string{
		"# /etc/zpinit/services/10_web.toml",
		"# the web server",
		`command = ["nginx"] # foreground`,
		"",
		"# /etc/hosts is not a header: wrong directory",
		`user = "www-data"`,
		`script = """`,
		"",
		"# /etc/zpinit/services/20_x.toml",
		"# unterminated string above",
		"",
		"# /etc/zpinit/services/20_worker.toml.disabled (disabled)",
		"# worker",
	}
	want := []string{
		header("# /etc/zpinit/services/10_web.toml"),
		faint("# the web server"),
		`command = ["nginx"] ` + faint("# foreground"),
		"",
		faint("# /etc/hosts is not a header: wrong directory"),
		`user = "www-data"`,
		`script = """`,
		"",
		// Follows a blank line and names a file in the services dir:
		// a header, which also ends the unterminated string.
		header("# /etc/zpinit/services/20_x.toml"),
		faint("# unterminated string above"),
		"",
		header("# /etc/zpinit/services/20_worker.toml.disabled (disabled)"),
		faint("# worker"),
	}
	got := colorizeCat(body)
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d:\n got %q\nwant %q", i, got[i], want[i])
		}
	}
	if out := colorizeCat(nil); len(out) != 0 {
		t.Errorf("colorizeCat(nil) = %q, want empty", out)
	}
}

// colorizeBody must only ever add escape codes: stripping them gives
// back the daemon's bytes, and machine-readable verbs are untouched.
func TestColorizeBody(t *testing.T) {
	strip := strings.NewReplacer(ansiReset, "", ansiRed, "", ansiBoldRed, "", ansiGreen, "",
		ansiYellow, "", ansiCyan, "", ansiBoldBlue, "", ansiFaint, "")
	cases := []struct {
		args    []string
		body    []string
		colored bool
	}{
		{[]string{"status"}, []string{"api   RUNNING   pid 1"}, true},
		{[]string{"status", "--verbose", "api"}, []string{"api   FATAL   x"}, true},
		{[]string{"status", "--json"}, []string{`{"name":"api","state":"RUNNING"}`}, false},
		{[]string{"status", "api", "--json"}, []string{"api   RUNNING   pid 1"}, false},
		{[]string{"cat", "api"}, []string{"# /etc/zpinit/services/api.toml", "# c"}, true},
		{[]string{"reread"}, []string{"+ api (will start)"}, true},
		{[]string{"update"}, []string{"- api (stopped)"}, true},
		{[]string{"reload"}, []string{"~ api (restarted)"}, true},
		{[]string{"reload", "api"}, []string{"api: reloaded"}, false},
		{[]string{"tail", "api"}, []string{"# log line", "+ diff-like log line"}, false},
		{[]string{"resolve", "api"}, []string{`{"path":"/etc/zpinit/services/api.toml"}`}, false},
		{[]string{"pid", "api"}, []string{"42"}, false},
	}
	for _, c := range cases {
		orig := strings.Join(c.body, "\n")
		got := strings.Join(colorizeBody(c.args, c.body), "\n")
		if strip.Replace(got) != orig {
			t.Errorf("%v: stripped output %q differs from input %q", c.args, strip.Replace(got), orig)
		}
		if colored := got != orig; colored != c.colored {
			t.Errorf("%v: coloured = %v, want %v (output %q)", c.args, colored, c.colored, got)
		}
		if strings.Join(c.body, "\n") != orig {
			t.Errorf("%v: colorizeBody modified its input", c.args)
		}
	}
}

package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

// testServices is what a daemon with a plain service, a replicated
// one and a second plain one reports.
func testServices(string) []serviceRow {
	return []serviceRow{
		{Name: "nginx", Service: "nginx"},
		{Name: "worker/0", Service: "worker"},
		{Name: "worker/1", Service: "worker"},
		{Name: "web", Service: "web"},
	}
}

func TestCompleteWords(t *testing.T) {
	cases := []struct {
		name  string
		words []string
		want  []string
		files bool
	}{
		{name: "nothing typed offers the commands", words: []string{""},
			want: []string{"cat", "completion", "help", "pid", "ready", "reload", "reread", "resolve", "restart", "shutdown", "signal", "start", "status", "stop", "tail", "update", "upgrade"}},
		{name: "no words at all", words: nil,
			want: []string{"cat", "completion", "help", "pid", "ready", "reload", "reread", "resolve", "restart", "shutdown", "signal", "start", "status", "stop", "tail", "update", "upgrade"}},
		{name: "command prefix", words: []string{"st"}, want: []string{"start", "status", "stop"}},
		{name: "options before the command", words: []string{"-"}, want: []string{"--color", "--help", "--socket", "--version"}},
		{name: "socket value is a file", words: []string{"--socket", ""}, files: true},
		{name: "color value", words: []string{"--color", "a"}, want: []string{"always", "auto"}},
		// bash splits at '=': on `--color=<Tab>` the '=' is the word
		// under the cursor, on `--color=al<Tab>` a word of its own.
		{name: "--color=<Tab>", words: []string{"--color", "="}, want: []string{"always", "auto", "never"}},
		{name: "--color=al<Tab>", words: []string{"--color", "=", "al"}, want: []string{"always"}},
		{name: "--socket=<Tab>", words: []string{"--socket", "="}, files: true},
		{name: "--color=<Tab> after the command", words: []string{"status", "--color", "="}, want: []string{"always", "auto", "never"}},
		{name: "command after options", words: []string{"--socket", "/tmp/s", "--color", "never", "up"}, want: []string{"update", "upgrade"}},

		{name: "targets with replicas and all", words: []string{"restart", ""},
			want: []string{"all", "nginx", "web", "worker", "worker/0", "worker/1"}},
		{name: "target prefix", words: []string{"stop", "w"}, want: []string{"web", "worker", "worker/0", "worker/1"}},
		{name: "replica prefix", words: []string{"stop", "worker/"}, want: []string{"worker/0", "worker/1"}},
		{name: "typed targets are not offered again, nor all", words: []string{"start", "nginx", "worker/0", ""},
			want: []string{"web", "worker", "worker/1"}},
		{name: "nothing after all", words: []string{"restart", "all", ""}},
		{name: "flag in between is not a target", words: []string{"start", "--wait", ""},
			want: []string{"all", "nginx", "web", "worker", "worker/0", "worker/1"}},
		{name: "command flags", words: []string{"start", "-"}, want: []string{"--color", "--wait"}},
		{name: "status flags", words: []string{"status", "--"}, want: []string{"--color", "--json", "--verbose"}},
		{name: "tail flags", words: []string{"tail", "nginx", "-"}, want: []string{"--color", "--follow", "-f"}},
		{name: "color value after the command", words: []string{"status", "--color", ""}, want: []string{"always", "auto", "never"}},

		// pid and tail are turned down for the bare name of a service
		// with several replicas.
		{name: "one process: replicas only as NAME/N", words: []string{"pid", ""}, want: []string{"nginx", "web", "worker/0", "worker/1"}},
		{name: "one process: prefix of a replicated service", words: []string{"tail", "w"}, want: []string{"web", "worker/0", "worker/1"}},
		{name: "one target only, second is nothing", words: []string{"tail", "nginx", ""}},
		{name: "config verbs take service names, no replicas", words: []string{"cat", ""}, want: []string{"nginx", "web", "worker"}},
		{name: "update names minus typed", words: []string{"update", "web", ""}, want: []string{"nginx", "worker"}},
		{name: "resolve takes one name", words: []string{"resolve", "nginx", ""}},

		{name: "signal: target first", words: []string{"signal", "ng"}, want: []string{"nginx"}},
		{name: "signal: then the signal", words: []string{"signal", "nginx", "U"}, want: []string{"USR1", "USR2"}},
		{name: "signal: SIG spelling", words: []string{"signal", "nginx", "SIGH"}, want: []string{"SIGHUP"}},
		{name: "signal: nothing third", words: []string{"signal", "nginx", "HUP", ""}},

		{name: "upgrade takes a file", words: []string{"upgrade", ""}, files: true},
		{name: "upgrade takes one file", words: []string{"upgrade", "/usr/local/bin/zpinit", ""}},
		{name: "completion shells", words: []string{"completion", ""}, want: []string{"bash"}},
		{name: "no arguments", words: []string{"reread", ""}},
		{name: "unknown command", words: []string{"frobnicate", ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, files := completeWords(tc.words, testServices)
			if files != tc.files {
				t.Errorf("files = %v, want %v", files, tc.files)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("candidates = %q\n            want %q", got, tc.want)
			}
		})
	}
}

// With no service to name (no daemon, or an empty one) 'all' would be
// the only candidate, and bash inserts a sole candidate unasked.
func TestCompleteWordsNeverAllAlone(t *testing.T) {
	none := func(string) []serviceRow { return nil }
	for _, verb := range []string{"start", "stop", "restart", "reload", "status", "ready"} {
		if got, _ := completeWords([]string{verb, ""}, none); len(got) != 0 {
			t.Errorf("%s with no services: candidates = %q, want none", verb, got)
		}
	}
	one := func(string) []serviceRow { return []serviceRow{{Name: "nginx", Service: "nginx"}} }
	got, _ := completeWords([]string{"stop", ""}, one)
	if want := []string{"all", "nginx"}; !reflect.DeepEqual(got, want) {
		t.Errorf("one service: candidates = %q, want %q", got, want)
	}
}

// The services are asked for on the socket the command line names,
// and not at all when no name is wanted (a Tab on a command name must
// not cost a round trip to the daemon).
func TestCompleteWordsSocket(t *testing.T) {
	var asked []string
	services := func(socket string) []serviceRow {
		asked = append(asked, socket)
		return nil
	}
	for _, words := range [][]string{
		{"st"},
		{"--socket", ""},
		{"start", "-"},
		{"upgrade", ""},
		{"signal", "nginx", ""},
	} {
		completeWords(words, services)
	}
	if len(asked) != 0 {
		t.Errorf("services were asked for on %q; no name was wanted", asked)
	}

	completeWords([]string{"--socket", "/tmp/a.sock", "stop", ""}, services)
	completeWords([]string{"--socket=/tmp/b.sock", "stop", ""}, services)
	completeWords([]string{"--socket", "=", "/tmp/c.sock", "stop", ""}, services)
	completeWords([]string{"stop", ""}, services)
	want := []string{"/tmp/a.sock", "/tmp/b.sock", "/tmp/c.sock", ""}
	if !reflect.DeepEqual(asked, want) {
		t.Errorf("asked on %q, want %q", asked, want)
	}
}

// A command that is in the help has to complete: its name, and what
// follows it.
func TestCompletionCoversHelp(t *testing.T) {
	for _, verb := range completionVerbs() {
		if _, ok := verbSpecs[verb]; !ok {
			t.Errorf("command %q is in the help but has no entry in verbSpecs", verb)
		}
	}
	verbs := map[string]bool{}
	for _, v := range completionVerbs() {
		verbs[v] = true
	}
	for verb := range verbSpecs {
		if !verbs[verb] {
			t.Errorf("verbSpecs has %q, which is not a command", verb)
		}
	}
	// Every flag a command advertises in its help line is offered.
	for _, sec := range ctlproto.HelpCommands() {
		for _, e := range sec.Entries {
			verb, _, _ := strings.Cut(e.Name, " ")
			for _, word := range strings.Fields(e.Text) {
				flag := strings.TrimRight(word, ".:,")
				if !strings.HasPrefix(flag, "-") || strings.Trim(flag, "-") == "" {
					continue
				}
				found := false
				for _, f := range verbSpecs[verb].flags {
					found = found || f == flag
				}
				if !found {
					t.Errorf("help for %q mentions %s, which completion does not offer", verb, flag)
				}
			}
		}
	}
}

// shortTempDir is t.TempDir with a short path: a unix socket address
// holds about a hundred bytes, and the test's own temp dir (named
// after the test, under a long system prefix on macOS) can exceed it.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "zpc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// fakeDaemon answers one request on a unix socket and returns what it
// was asked.
func fakeDaemon(t *testing.T, resp *ctlproto.Response) (socket string, got <-chan *ctlproto.Request) {
	t.Helper()
	socket = filepath.Join(shortTempDir(t), "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan *ctlproto.Request, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		pc := ctlproto.NewConn(conn)
		req, err := pc.ReadRequest()
		if err != nil {
			return
		}
		ch <- req
		_ = pc.WriteResponse(resp)
	}()
	return socket, ch
}

func TestQueryServices(t *testing.T) {
	socket, got := fakeDaemon(t, &ctlproto.Response{Code: ctlproto.CodeOK, Msg: "ok", Body: []string{
		`{"name":"nginx","service":"nginx","replica_index":null,"state":"RUNNING"}`,
		`{"name":"worker/0","service":"worker","replica_index":0,"state":"RUNNING"}`,
		`not json`,
		`{"name":"old/1"}`,
	}})
	rows := queryServices(socket)
	want := []serviceRow{
		{Name: "nginx", Service: "nginx"},
		{Name: "worker/0", Service: "worker"},
		{Name: "old/1", Service: "old"},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %+v, want %+v", rows, want)
	}
	req := <-got
	if req.Verb != "status" || !reflect.DeepEqual(req.Args, []string{"--json"}) {
		t.Errorf("asked %q %q, want status --json", req.Verb, req.Args)
	}
}

func TestQueryServicesFailsQuietly(t *testing.T) {
	if rows := queryServices(filepath.Join(shortTempDir(t), "nothing-here")); rows != nil {
		t.Errorf("no daemon: rows = %+v, want none", rows)
	}
	socket, _ := fakeDaemon(t, &ctlproto.Response{Code: ctlproto.CodeFailed, Msg: "no"})
	if rows := queryServices(socket); rows != nil {
		t.Errorf("failed status: rows = %+v, want none", rows)
	}
}

func TestRunComplete(t *testing.T) {
	socket, _ := fakeDaemon(t, &ctlproto.Response{Code: ctlproto.CodeOK, Msg: "ok", Body: []string{
		`{"name":"nginx","service":"nginx"}`,
		`{"name":"web","service":"web"}`,
	}})
	env := func(k string) string {
		if k == "ZPINIT_SOCKET" {
			return socket
		}
		return ""
	}
	var out bytes.Buffer
	runComplete([]string{"stop", ""}, &out, env)
	if got, want := out.String(), "all\nnginx\nweb\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}

	out.Reset()
	runComplete([]string{"upgrade", ""}, &out, env)
	if got, want := out.String(), completeFiles+"\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}

	// No daemon: commands still complete, names silently do not.
	none := func(string) string { return filepath.Join(shortTempDir(t), "gone") }
	out.Reset()
	runComplete([]string{"rer"}, &out, none)
	if got, want := out.String(), "reread\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	out.Reset()
	runComplete([]string{"pid", ""}, &out, none)
	if out.Len() != 0 {
		t.Errorf("no daemon: output = %q, want nothing", out.String())
	}
}

func TestRunCompletion(t *testing.T) {
	var out bytes.Buffer
	if code := runCompletion([]string{"bash"}, &out); code != ctlproto.CodeOK {
		t.Errorf("bash: exit %d, want 0", code)
	}
	script := out.String()
	for _, want := range []string{"complete -F _zpctl zpctl", `"$1" __complete`, completeFiles, "compopt -o default"} {
		if !strings.Contains(script, want) {
			t.Errorf("script does not contain %q", want)
		}
	}
	// The script must work without the bash-completion package.
	for _, helper := range []string{"_init_completion", "_get_comp_words_by_ref", "__ltrim_colon_completions", "_filedir"} {
		if strings.Contains(script, helper) {
			t.Errorf("script uses %s, which only the bash-completion package provides", helper)
		}
	}

	for _, args := range [][]string{nil, {"powershell"}, {"bash", "extra"}} {
		out.Reset()
		if code := runCompletion(args, &out); code != ctlproto.CodeFailed {
			t.Errorf("%q: exit %d, want %d", args, code, ctlproto.CodeFailed)
		}
		if out.Len() != 0 {
			t.Errorf("%q: printed %q to stdout on an error", args, out.String())
		}
	}
}

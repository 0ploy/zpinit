package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/0ploy/zpinit/internal/ctlproto"
)

// Shell completion has two halves. `zpctl completion bash` prints a
// script that is a few lines of glue and knows nothing about zpctl's
// commands: on every Tab it runs `zpctl __complete WORD...` with the
// words typed so far and offers the lines that come back. All the
// knowledge is here, in one place for every shell and under test.

// completeFiles is the one answer of `__complete` that is not a
// candidate: it tells the script to complete a file name. No command,
// option or service name starts with a colon.
const completeFiles = ":files"

// bashCompletion is what `zpctl completion bash` prints. It uses only
// bash builtins (no bash-completion package: containers rarely have
// it), and calls zpctl by the name it was typed with ($1), so a zpctl
// that is not on PATH completes too.
const bashCompletion = `# bash completion for zpctl.
# Load it in the current shell:   source <(zpctl completion bash)
# For every shell, put that line into /etc/bash.bashrc (or ~/.bashrc).
_zpctl() {
    local out
    COMPREPLY=()
    out=$("$1" __complete "${COMP_WORDS[@]:1:COMP_CWORD}" 2>/dev/null) || return 0
    if [[ $out == "` + completeFiles + `" ]]; then
        # No candidates plus this option: readline completes the file
        # name itself (~, quotes and escaped spaces included). Set here
        # and not on the 'complete' line, so that it only applies where
        # a file is wanted.
        compopt -o default
        return 0
    fi
    [[ -n $out ]] && mapfile -t COMPREPLY <<<"$out"
    return 0
}
complete -F _zpctl zpctl
`

// completionShells lists what `zpctl completion` can print.
var completionShells = []string{"bash"}

// runCompletion handles `zpctl completion SHELL`. It returns the exit
// code.
func runCompletion(args []string, stdout io.Writer) int {
	if len(args) != 1 {
		errorf("usage: zpctl completion %s", strings.Join(completionShells, "|"))
		return ctlproto.CodeFailed
	}
	switch args[0] {
	case "bash":
		fmt.Fprint(stdout, bashCompletion)
		return ctlproto.CodeOK
	}
	errorf("completion: unsupported shell %q (supported: %s)", args[0], strings.Join(completionShells, ", "))
	return ctlproto.CodeFailed
}

// argKind is what a command takes after its name.
type argKind int

const (
	argNone    argKind = iota
	argTargets         // any number of NAME or NAME/N, or 'all' alone
	argTarget          // one process: NAME, or NAME/N of a replicated service
	argNames           // any number of service names
	argName            // one service name
	argSignal          // NAME[/N], then a signal
	argFile            // one file path
	argShell           // one of completionShells
)

type verbSpec struct {
	flags []string
	args  argKind
}

// verbSpecs says what follows each command. TestCompletionCoversHelp
// fails when a command is in the help and not here.
//
// Every name offered comes from `status`, that is from the services
// zpinit has loaded. cat, resolve and update read the files on disk and
// so also take names completion cannot know: a .disabled service, or a
// file added since the last update. Those have to be typed; a daemon
// verb only to list them is not worth it.
var verbSpecs = map[string]verbSpec{
	"start":      {flags: []string{"--wait"}, args: argTargets},
	"stop":       {flags: []string{"--no-wait"}, args: argTargets},
	"restart":    {flags: []string{"--wait"}, args: argTargets},
	"reload":     {args: argTargets},
	"signal":     {args: argSignal},
	"status":     {flags: []string{"--verbose", "--json"}, args: argTargets},
	"ready":      {args: argTargets},
	"pid":        {args: argTarget},
	"tail":       {flags: []string{"--follow", "-f"}, args: argTarget},
	"cat":        {args: argNames},
	"resolve":    {args: argName},
	"reread":     {},
	"update":     {args: argNames},
	"shutdown":   {},
	"upgrade":    {args: argFile},
	"help":       {},
	"completion": {args: argShell},
}

// globalFlags are zpctl's own options, valid before the command.
var globalFlags = []string{"--socket", "--color", "--version", "--help"}

// completionSignals are the signals worth offering; `zpctl signal`
// accepts every name the daemon knows.
var completionSignals = []string{"HUP", "INT", "QUIT", "TERM", "KILL", "USR1", "USR2", "STOP", "CONT", "WINCH"}

// completionVerbs lists the commands in help order: the daemon's, then
// the ones only the client has.
func completionVerbs() []string {
	var out []string
	seen := map[string]bool{}
	add := func(v string) {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, sec := range ctlproto.HelpCommands() {
		for _, e := range sec.Entries {
			verb, _, _ := strings.Cut(e.Name, " ")
			add(verb)
		}
	}
	add("completion")
	return out
}

// serviceRow is one line of `status --json`, as far as completion
// needs it.
type serviceRow struct {
	Name    string `json:"name"`    // with /N for a replica
	Service string `json:"service"` // without
}

// completeWords answers one Tab. words is everything typed after
// "zpctl" up to the cursor; the last one is the word being completed
// and may be empty. services is asked for the running services only
// when a name is wanted, with the socket the words name ("" for the
// default). files means: complete a file name instead.
func completeWords(words []string, services func(socket string) []serviceRow) (candidates []string, files bool) {
	if len(words) == 0 {
		words = []string{""}
	}
	cur := words[len(words)-1]
	// bash splits `--color=auto` into three words at the '=', and on
	// `--color=<Tab>` the '=' itself is the word under the cursor.
	if cur == "=" {
		cur = ""
	}

	var prev []string
	for _, w := range words[:len(words)-1] {
		if w != "=" {
			prev = append(prev, w)
		}
	}

	var (
		socket, verb string
		args         []string
		pending      string // the option whose value cur is
	)
	for i := 0; i < len(prev); i++ {
		w := prev[i]
		if !strings.HasPrefix(w, "-") {
			if verb == "" {
				verb = w
			} else {
				args = append(args, w)
			}
			continue
		}
		name, val, hasVal := strings.Cut(w, "=")
		name = "--" + strings.TrimLeft(name, "-")
		// --socket only before the command; --color on either side.
		takesValue := name == "--color" || (name == "--socket" && verb == "")
		if !takesValue {
			continue
		}
		if !hasVal {
			if i+1 == len(prev) {
				pending = name
				break
			}
			i++
			val = prev[i]
		}
		if name == "--socket" {
			socket = val
		}
	}

	switch pending {
	case "--socket":
		return nil, true
	case "--color":
		return matching([]string{"auto", "always", "never"}, cur), false
	}

	if verb == "" {
		if strings.HasPrefix(cur, "-") {
			return matching(globalFlags, cur), false
		}
		return matching(completionVerbs(), cur), false
	}
	spec, ok := verbSpecs[verb]
	if !ok {
		return nil, false
	}
	if strings.HasPrefix(cur, "-") {
		return matching(append(append([]string{}, spec.flags...), "--color"), cur), false
	}

	names := func(replicas bool) []string {
		var out []string
		for _, r := range services(socket) {
			out = append(out, r.Service)
			if replicas && r.Name != r.Service {
				out = append(out, r.Name)
			}
		}
		return out
	}
	// pid and tail act on one process: zpinit turns the bare name of a
	// service with several replicas down ("specify which one"), so
	// only its NAME/N forms are offered.
	single := func() []string {
		var out []string
		for _, r := range services(socket) {
			out = append(out, r.Name)
		}
		return out
	}

	switch spec.args {
	case argFile:
		return nil, len(args) == 0
	case argShell:
		if len(args) == 0 {
			return matching(completionShells, cur), false
		}
	case argSignal:
		switch len(args) {
		case 0:
			return matching(names(true), cur), false
		case 1:
			return matching(signalCandidates(cur), cur), false
		}
	case argTarget:
		if len(args) == 0 {
			return matching(single(), cur), false
		}
	case argName:
		if len(args) == 0 {
			return matching(names(false), cur), false
		}
	case argNames:
		return matching(without(names(false), args), cur), false
	case argTargets:
		// 'all' is only valid alone.
		if len(args) == 1 && args[0] == "all" {
			return nil, false
		}
		all := names(true)
		c := without(all, args)
		// Never 'all' on its own: with no daemon to ask (or no service)
		// it would be the only candidate, and bash inserts a sole
		// candidate without asking. `zpctl stop <Tab>` must not turn
		// into `zpctl stop all` by itself.
		if len(args) == 0 && len(all) > 0 {
			c = append(c, "all")
		}
		return matching(c, cur), false
	}
	return nil, false
}

// signalCandidates offers the signals in the spelling being typed:
// HUP, or SIGHUP once the word starts with SIG.
func signalCandidates(cur string) []string {
	if !strings.HasPrefix(cur, "SIG") {
		return completionSignals
	}
	out := make([]string, len(completionSignals))
	for i, s := range completionSignals {
		out[i] = "SIG" + s
	}
	return out
}

// matching returns the candidates that start with prefix, sorted and
// without duplicates.
func matching(candidates []string, prefix string) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range candidates {
		if c != "" && strings.HasPrefix(c, prefix) && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}

// without drops the candidates that were already typed.
func without(candidates, typed []string) []string {
	used := map[string]bool{}
	for _, t := range typed {
		used[t] = true
	}
	var out []string
	for _, c := range candidates {
		if !used[c] {
			out = append(out, c)
		}
	}
	return out
}

// queryServices asks the running zpinit for its services. Completion
// must never hang a prompt or print into it, so the deadlines are
// short and every failure (no daemon, wrong user, old daemon) is
// simply "no names".
func queryServices(socket string) []serviceRow {
	conn, err := net.DialTimeout("unix", socket, 300*time.Millisecond)
	if err != nil {
		return nil
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	pc := ctlproto.NewConn(conn)
	if err := pc.WriteRequest(&ctlproto.Request{Verb: "status", Args: []string{"--json"}}); err != nil {
		return nil
	}
	resp, err := pc.ReadResponse()
	if err != nil || resp.Code != ctlproto.CodeOK {
		return nil
	}
	var rows []serviceRow
	for _, line := range resp.Body {
		var r serviceRow
		if json.Unmarshal([]byte(line), &r) == nil && r.Name != "" {
			if r.Service == "" {
				r.Service, _, _ = strings.Cut(r.Name, "/")
			}
			rows = append(rows, r)
		}
	}
	return rows
}

// runComplete handles the hidden `zpctl __complete WORD...`. It always
// exits 0: a completion that fails offers nothing.
func runComplete(words []string, stdout io.Writer, getenv func(string) string) {
	candidates, files := completeWords(words, func(socket string) []serviceRow {
		if socket == "" {
			socket = getenv("ZPINIT_SOCKET")
		}
		if socket == "" {
			socket = defaultSocket
		}
		return queryServices(socket)
	})
	if files {
		fmt.Fprintln(stdout, completeFiles)
		return
	}
	for _, c := range candidates {
		fmt.Fprintln(stdout, c)
	}
}

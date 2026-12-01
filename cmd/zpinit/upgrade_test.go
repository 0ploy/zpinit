package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/handover"
)

func stateBlob(t *testing.T, edit func(*handover.State)) []byte {
	t.Helper()
	st := &handover.State{
		FromVersion:   "v1",
		ConfigDir:     "/etc/zpinit",
		ControlSocket: "/run/custom.sock",
		Args:          []string{"--config", "/etc/zpinit", "--skip-entrypoint"},
		Config: config.Source{
			HasGlobals: true,
			Globals:    "default_stop_timeout = \"7s\"\n",
			Services: map[string]string{
				"10_db.toml":  "command = [\"db\"]\n",
				"20_web.toml": "command = [\"web\"]\nreplicas = 2\n",
			},
		},
		Runners: []handover.Runner{
			{File: "10_db.toml", Name: "db", State: "running", PID: 100},
			{File: "20_web.toml", Index: 0, Name: "web/0", State: "running", PID: 101},
			{File: "20_web.toml", Index: 1, Name: "web/1", State: "backoff"},
		},
	}
	if edit != nil {
		edit(st)
	}
	blob, err := st.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func TestPlanResume(t *testing.T) {
	plan, err := planResume(stateBlob(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if plan.cfg.Dir != "/etc/zpinit" || len(plan.cfg.Services) != 2 {
		t.Errorf("config = dir %q, %d services", plan.cfg.Dir, len(plan.cfg.Services))
	}
	if got := plan.cfg.Services[0].StopTimeout.Std().String(); got != "7s" {
		t.Errorf("db stop_timeout = %s; the globals text was not applied", got)
	}
	// The socket is where the previous image was bound, not what the
	// config text (here: nothing, so the default) says.
	if plan.cfg.Globals.ControlSocket != "/run/custom.sock" {
		t.Errorf("control socket = %q, want the running one", plan.cfg.Globals.ControlSocket)
	}
}

// Everything the real takeover would trip over has to be a refusal
// here, because here is what the pre-flight check runs.
func TestPlanResume_Refusals(t *testing.T) {
	cases := map[string]struct {
		blob []byte
		want string
	}{
		"garbage": {[]byte("{"), "decode upgrade state"},
		"another format": {
			[]byte(fmt.Sprintf(`{"format":%d,"config_dir":"/etc/zpinit"}`, handover.Format+1)),
			"understands format",
		},
		"no config dir": {stateBlob(t, func(s *handover.State) { s.ConfigDir = "" }), "no config directory"},
		"a flag this version does not have": {
			stateBlob(t, func(s *handover.State) { s.Args = []string{"--config", "/etc/zpinit", "--retired-flag"} }),
			"does not accept the command line zpinit is running with (--config /etc/zpinit --retired-flag)",
		},
		"a command line that would wrap a command": {
			stateBlob(t, func(s *handover.State) { s.Args = []string{"--", "nginx"} }),
			"names a command",
		},
		"globals that do not load": {
			stateBlob(t, func(s *handover.State) { s.Config.Globals = "boot_timeout = [" }),
			"does not accept the running configuration",
		},
		"a running service whose file this version rejects": {
			stateBlob(t, func(s *handover.State) { s.Config.Services["10_db.toml"] = "command = [\"db\"]\nretired_key = 1\n" }),
			"does not accept 10_db.toml, which db is running from",
		},
		"an instance without a service file": {
			stateBlob(t, func(s *handover.State) { delete(s.Config.Services, "20_web.toml") }),
			"no service file 20_web.toml",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := planResume(tc.blob); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("planResume = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
}

// A broken file nobody is running from does not stand in the way: it is
// skipped after the upgrade exactly as it was before.
func TestPlanResume_BrokenFileWithoutInstances(t *testing.T) {
	plan, err := planResume(stateBlob(t, func(s *handover.State) {
		s.Config.Services["30_broken.toml"] = "command = ["
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.cfg.SkippedFiles) != 1 || plan.cfg.SkippedFiles[0].File != "30_broken.toml" {
		t.Errorf("skipped = %+v, want the broken file", plan.cfg.SkippedFiles)
	}
}

// The command line the running zpinit was started with has to mean the
// same thing to the binary that replaces it: exec'd with a flag it does
// not know, a zpinit exits before it can do anything else.
func TestCheckArgs(t *testing.T) {
	for _, ok := range [][]string{
		nil,
		{"--config", "/etc/zpinit"},
		{"-config=/etc/zpinit", "--skip-entrypoint"},
	} {
		if err := checkArgs(ok); err != nil {
			t.Errorf("checkArgs(%q) = %v, want accepted", ok, err)
		}
	}
	for _, bad := range [][]string{
		{"--no-such-flag"},
		{"--config"},                  // value missing
		{"--config", "/etc", "nginx"}, // a command: wrap mode
		{"--", "sh"},                  // likewise
		{"--version"},                 // prints and exits
		{"--plan"},
		{"--doctor"},
		{"--check-config", "/etc/zpinit"},
		{"--upgrade-check"},
	} {
		if err := checkArgs(bad); err == nil {
			t.Errorf("checkArgs(%q) accepted", bad)
		}
	}
}

func TestCheckAnswerOK(t *testing.T) {
	good := fmt.Sprintf("%s format=%d version=v9\n", upgradeCheckToken, handover.Format)
	if !checkAnswerOK(good) {
		t.Errorf("rejected %q", good)
	}
	for _, bad := range []string{
		"",                       // /bin/true
		"ok\n",                   // something that prints
		upgradeCheckToken + "\n", // no format
		"noise\n" + good,         // not on the first line
		strings.ToUpper(good),    // not the token
		fmt.Sprintf("%s format=%d version=v9\n", upgradeCheckToken, handover.Format+1),
	} {
		if checkAnswerOK(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestUpgradeEnviron(t *testing.T) {
	fds := handover.FDs{State: 7, Rollback: 8, Lock: 9, Reply: -1}
	env := []string{
		"PATH=/bin",
		handover.EnvFDs + "=state=3",       // stale
		handover.EnvRollback + "=old news", // stale
		"KEEP=1",
	}
	got := upgradeEnviron(env, fds, "")
	want := []string{"PATH=/bin", "KEEP=1", handover.EnvFDs + "=" + fds.Env()}
	if !slices.Equal(got, want) {
		t.Errorf("env = %q, want %q", got, want)
	}
	// A rollback reason is one line, however it was phrased.
	got = upgradeEnviron(env, fds, "it broke:\n  badly\n")
	if last := got[len(got)-1]; last != handover.EnvRollback+"=it broke: badly" {
		t.Errorf("rollback entry = %q", last)
	}
}

func TestTakeoverReply(t *testing.T) {
	old := version
	version = "v2"
	defer func() { version = old }()
	st := &handover.State{FromVersion: "v1"}

	up := takeoverReply(&resumeInfo{state: st}, 3, 1, nil)
	if up.Code != 0 || !strings.Contains(up.Msg, "zpinit v1 -> v2") || !strings.Contains(up.Msg, "3 service instance(s) kept running, 1 started") {
		t.Errorf("upgrade reply = %d %q", up.Code, up.Msg)
	}
	// A rollback ends well and is still a failed upgrade.
	back := takeoverReply(&resumeInfo{state: st, rolledBack: "boom"}, 3, 0, nil)
	if back.Code == 0 || !strings.Contains(back.Msg, "rolled back") || !strings.Contains(back.Msg, "boom") {
		t.Errorf("rollback reply = %d %q", back.Code, back.Msg)
	}
	// Upgraded, but unreachable from now on: the operator has to know.
	deaf := takeoverReply(&resumeInfo{state: st}, 3, 0, errors.New("listen: no such directory"))
	if deaf.Code == 0 || !strings.Contains(deaf.Msg, "control socket") || !strings.Contains(deaf.Msg, "no such directory") {
		t.Errorf("reply without a socket = %d %q", deaf.Code, deaf.Msg)
	}
}

func TestFirstLine(t *testing.T) {
	if got := firstLine("\n\n  flag provided but not defined: -upgrade-check  \nUsage of zpinit:\n"); got != "flag provided but not defined: -upgrade-check" {
		t.Errorf("firstLine = %q", got)
	}
	if got := firstLine("  \n"); got != "" {
		t.Errorf("firstLine of blanks = %q", got)
	}
}

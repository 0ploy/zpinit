package handover

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/0ploy/zpinit/internal/config"
)

func sampleState() *State {
	return &State{
		FromVersion:   "v1.2.3",
		Args:          []string{"--config", "/etc/zpinit"},
		ConfigDir:     "/etc/zpinit",
		ControlSocket: "/run/zpinit.sock",
		Config: config.Source{
			HasGlobals: true,
			Globals:    "boot_timeout = \"5s\"\n",
			Services:   map[string]string{"10_a.toml": "command = [\"a\"]\n"},
			Unreadable: map[string]string{"20_b.toml": "permission denied"},
		},
		ContainerEnv: map[string]string{"PATH": "/bin", "SECRET": "line1\nline2"},
		ScriptEnv:    map[string]string{"FROM_SCRIPT": "yes"},
		Runners: []Runner{
			{
				File: "10_a.toml", Index: 2, Name: "a/2", State: "running", PID: 4711,
				UpSince: time.Unix(1700000000, 0).UTC(), Crashes: 1, NextDelay: 4 * time.Second,
				TotalSpawns: 9, Ready: true,
				LastExit: Exit{PID: 4000, Signal: 11, Signaled: true, OOMKilled: true},
			},
			{
				File: "10_a.toml", Index: 0, Name: "a/0", State: "stopped", StoppedManually: true,
				LastExit:     Exit{PID: 3999, ExitCode: 3},
				LastTerminal: Terminal{State: "stopped", Manual: true, Valid: true},
			},
		},
	}
}

func TestStateRoundTrip(t *testing.T) {
	in := sampleState()
	blob, err := in.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	out, err := Unmarshal(blob)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Errorf("round trip changed the state:\n got %+v\nwant %+v", out, in)
	}
	if out.Format != Format {
		t.Errorf("Format = %d, want %d stamped by Marshal", out.Format, Format)
	}
}

// A reader must turn down a layout it does not know, and must not
// choke on a field a later version added.
func TestUnmarshalVersioning(t *testing.T) {
	for _, format := range []int{0, Format + 1} {
		blob, _ := json.Marshal(map[string]any{"format": format, "config_dir": "/etc/zpinit"})
		if _, err := Unmarshal(blob); err == nil || !strings.Contains(err.Error(), "format") {
			t.Errorf("format %d: err = %v, want a format refusal", format, err)
		}
	}
	blob, _ := json.Marshal(map[string]any{
		"format": Format, "config_dir": "/etc/zpinit", "added_later": true,
		"runners": []map[string]any{{"file": "a.toml", "state": "running", "pid": 5, "added_later": 1}},
	})
	st, err := Unmarshal(blob)
	if err != nil {
		t.Fatalf("an unknown field is not an error: %v", err)
	}
	if len(st.Runners) != 1 || st.Runners[0].PID != 5 {
		t.Errorf("runners = %+v", st.Runners)
	}
	if _, err := Unmarshal([]byte("not json")); err == nil {
		t.Error("garbage decoded")
	}
}

func TestFDs(t *testing.T) {
	f := FDs{State: 7, Rollback: 8, Lock: -1, Reply: 11, Listener: 12}
	got, err := ParseFDs(f.Env())
	if err != nil || got != f {
		t.Fatalf("ParseFDs(%q) = %+v, %v; want %+v", f.Env(), got, err, f)
	}
	if all := f.All(); !reflect.DeepEqual(all, []int{7, 8, 11, 12}) {
		t.Errorf("All() = %v, want the four that are present", all)
	}
	// A key from a later version is skipped, not an error.
	if got, err := ParseFDs("state=7,novel=9"); err != nil || got.State != 7 || got.Rollback != -1 {
		t.Errorf("unknown key: %+v, %v", got, err)
	}
	for _, bad := range []string{
		"",                   // nothing
		"rollback=8",         // no state
		"state=-1",           // absent state
		"state=1",            // a standard stream
		"state=7,rollback=2", // a standard stream
		"state=x",            // not a number
		"state",              // no value
	} {
		if _, err := ParseFDs(bad); err == nil {
			t.Errorf("ParseFDs(%q) accepted", bad)
		}
	}
}

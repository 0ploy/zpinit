package handover

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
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

func isNonblocking(t *testing.T, fd int) bool {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFL, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	return flags&syscall.O_NONBLOCK != 0
}

// Taking a listener's descriptor number must leave the listener as it
// was. os.File.Fd does not: it switches the shared socket to blocking
// mode, after which Close no longer interrupts an Accept in flight.
func TestRawFD_LeavesTheSocketNonblocking(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "zpr")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	accepting := make(chan struct{})
	accepted := make(chan error, 1)
	go func() {
		close(accepting)
		_, err := l.Accept()
		accepted <- err
	}()
	<-accepting
	time.Sleep(50 * time.Millisecond) // let Accept park

	f, err := l.(*net.UnixListener).File()
	if err != nil {
		t.Fatal(err)
	}
	fd, err := RawFD(f)
	if err != nil || fd < 3 {
		t.Fatalf("RawFD = %d, %v", fd, err)
	}
	if !isNonblocking(t, fd) {
		t.Fatal("the listening socket was switched to blocking mode")
	}
	f.Close()

	closed := make(chan struct{})
	go func() { l.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close hangs behind the Accept in flight")
	}
	select {
	case err := <-accepted:
		if err == nil {
			t.Error("Accept returned a connection after Close")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the Accept in flight never returned")
	}

	if _, err := RawFD(f); err == nil {
		t.Error("RawFD on a closed file returned a number")
	}
}

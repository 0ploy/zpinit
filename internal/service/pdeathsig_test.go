package service

import (
	"testing"
	"time"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/reaper"
)

func pretendInit(t *testing.T, on bool) {
	t.Helper()
	old := selfIsInit
	selfIsInit = on
	t.Cleanup(func() { selfIsInit = old })
}

// The parent-death signal is for a zpinit that is not PID 1, and a
// service can decline it there. As PID 1 it is never armed, whatever
// the service file says: it would kill the service across an in-place
// upgrade, and the kernel ends the namespace with PID 1 regardless.
func TestArmPdeathsig(t *testing.T) {
	for _, tc := range []struct{ init, wanted, want bool }{
		{init: false, wanted: true, want: true},
		{init: false, wanted: false, want: false},
		{init: true, wanted: true, want: false},
		{init: true, wanted: false, want: false},
	} {
		pretendInit(t, tc.init)
		if got := armPdeathsig(tc.wanted); got != tc.want {
			t.Errorf("armPdeathsig(%v) as init=%v = %v, want %v", tc.wanted, tc.init, got, tc.want)
		}
	}
}

// Spawn records on the Process what the child was started with: that
// is what `zpctl upgrade` looks at to know whether the switch would
// kill it.
func TestSpawn_RecordsPdeathsig(t *testing.T) {
	no := false
	for _, tc := range []struct {
		name string
		init bool
		opt  *bool
		want bool
	}{
		{name: "default, not init", want: true},
		{name: "opted out, not init", opt: &no, want: false},
		{name: "default, as init", init: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pretendInit(t, tc.init)
			r := reaper.New(discardLogger())
			defer drainReaper(t, r)()
			p, err := Spawn(config.Service{Name: "svc", Command: []string{"/bin/sh", "-c", ":"}, Pdeathsig: tc.opt}, nil, r, discardLogger())
			if err != nil {
				t.Fatal(err)
			}
			if p.Pdeathsig != tc.want {
				t.Errorf("Process.Pdeathsig = %v, want %v", p.Pdeathsig, tc.want)
			}
			select {
			case <-p.Exit:
			case <-time.After(3 * time.Second):
				t.Fatal("child never exited")
			}
		})
	}
}

package supervisor

import (
	"context"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/ctlproto"
	"github.com/0ploy/zpinit/internal/reaper"
)

// `zpctl stop` answers when the service has stopped, not when the stop
// is queued. A caller that goes on to work on the service's files (a
// database restore deleting the data directory) relies on that, and so
// does every script written against supervisorctl, which has always
// waited. These tests pin the wait, its opt-out and the answer lines.

// stopResult runs a control verb in the background, so a test can look
// at the service while the verb is still waiting.
func stopResult(s *ControlServer, ctx context.Context, action string, args ...string) <-chan *ctlproto.Response {
	ch := make(chan *ctlproto.Response, 1)
	go func() { ch <- s.cmdStartStopRestart(ctx, args, action) }()
	return ch
}

func TestCmdStop_AnswersOnceStopped(t *testing.T) {
	for _, args := range [][]string{{"app"}, {"--wait", "app"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			f := newWatcherFixture(t, config.RestartAlways)
			p := f.boot(t)
			s := &ControlServer{orch: f.o, log: testLog()}

			done := stopResult(s, context.Background(), "stop", args...)
			waitForSignal(t, p)
			select {
			case resp := <-done:
				t.Fatalf("stop answered while the child was still alive: %+v", resp)
			case <-time.After(100 * time.Millisecond):
			}

			p.pushExit(reaper.ExitInfo{Signaled: true, Signal: syscall.SIGTERM})
			resp := <-done
			if resp.Code != 0 {
				t.Fatalf("stop: Code = %d, Msg = %q", resp.Code, resp.Msg)
			}
			if len(resp.Body) != 1 || resp.Body[0] != "app: stopped" {
				t.Errorf("stop body = %q, want [app: stopped]", resp.Body)
			}
			if st := f.r.State(); st != StateStopped {
				t.Errorf("state after stop = %s, want stopped", st)
			}
		})
	}
}

func TestCmdStop_NoWaitAnswersAtOnce(t *testing.T) {
	f := newWatcherFixture(t, config.RestartAlways)
	p := f.boot(t)
	s := &ControlServer{orch: f.o, log: testLog()}

	// The child is still alive: the answer must not claim it stopped.
	resp := s.cmdStartStopRestart(context.Background(), []string{"--no-wait", "app"}, "stop")
	if resp.Code != 0 {
		t.Fatalf("stop --no-wait: Code = %d, Msg = %q", resp.Code, resp.Msg)
	}
	if len(resp.Body) != 1 || resp.Body[0] != "app: stopping" {
		t.Errorf("stop --no-wait body = %q, want [app: stopping]", resp.Body)
	}

	waitForSignal(t, p)
	p.pushExit(reaper.ExitInfo{Signaled: true, Signal: syscall.SIGTERM})
	waitForState(t, f.r, StateStopped)

	// Nothing left to wait for: both forms say what is true.
	for _, args := range [][]string{{"--no-wait", "app"}, {"app"}} {
		resp := s.cmdStartStopRestart(context.Background(), args, "stop")
		if resp.Code != 0 || len(resp.Body) != 1 || resp.Body[0] != "app: stopped" {
			t.Errorf("stop %v on a stopped service: Code = %d, body = %q, want [app: stopped]",
				args, resp.Code, resp.Body)
		}
	}
}

// A child that does not end within the budget is an operation failure
// with the state it is stuck in, never a silent "stopped".
func TestCmdStop_ReportsChildThatDoesNotStop(t *testing.T) {
	f := newWatcherFixture(t, config.RestartAlways)
	p := f.boot(t)
	s := &ControlServer{orch: f.o, log: testLog()}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	resp := s.cmdStartStopRestart(ctx, []string{"app"}, "stop")
	if resp.Code != 1 {
		t.Errorf("stop of a child that stays alive: Code = %d, want 1", resp.Code)
	}
	want := "app: stop failed: did not stop within timeout (state=stopping)"
	if len(resp.Body) != 1 || !strings.HasPrefix(resp.Body[0], want) {
		t.Errorf("body = %q, want prefix %q", resp.Body, want)
	}

	// Let the runner finish so the fixture's cleanup is not left with a
	// child it believes alive.
	waitForSignal(t, p)
	p.pushExit(reaper.ExitInfo{Signaled: true, Signal: syscall.SIGTERM})
	waitForState(t, f.r, StateStopped)
}

func TestCmdStartRestart_AnswerLines(t *testing.T) {
	f := newWatcherFixture(t, config.RestartAlways)
	s := &ControlServer{orch: f.o, log: testLog()}

	resp := s.cmdStartStopRestart(context.Background(), []string{"app"}, "start")
	if resp.Code != 0 || len(resp.Body) != 1 || resp.Body[0] != "app: started" {
		t.Fatalf("start: Code = %d, body = %q, want [app: started]", resp.Code, resp.Body)
	}
	waitForState(t, f.r, StateRunning)
	p := <-f.procs

	done := stopResult(s, context.Background(), "restart", "app")
	waitForSignal(t, p)
	p.pushExit(reaper.ExitInfo{Signaled: true, Signal: syscall.SIGTERM})
	resp = <-done
	if resp.Code != 0 || len(resp.Body) != 1 || resp.Body[0] != "app: restarted" {
		t.Errorf("restart: Code = %d, body = %q, want [app: restarted]", resp.Code, resp.Body)
	}
}

func TestCmdStartStopRestart_WaitFlags(t *testing.T) {
	f := newWatcherFixture(t, config.RestartAlways)
	s := &ControlServer{orch: f.o, log: testLog()}

	cases := []struct {
		action string
		args   []string
		want   string
	}{
		{"start", []string{"--no-wait", "app"}, "--no-wait is only valid for stop"},
		{"restart", []string{"--no-wait", "app"}, "--no-wait is only valid for stop"},
		{"stop", []string{"--wait", "--no-wait", "app"}, "--wait and --no-wait cannot be combined"},
		{"stop", []string{"--no-wait"}, "usage: stop [--no-wait] NAME [NAME...] | stop all"},
		{"start", nil, "usage: start [--wait] NAME [NAME...] | start all"},
	}
	for _, c := range cases {
		resp := s.cmdStartStopRestart(context.Background(), c.args, c.action)
		if resp.Code == 0 || resp.Msg != c.want {
			t.Errorf("%s %v: Code = %d, Msg = %q, want %q", c.action, c.args, resp.Code, resp.Msg, c.want)
		}
	}
	if st := f.r.State(); st != StatePending {
		t.Errorf("a rejected request changed the service: state = %s", st)
	}

	// The flag is not a service name: `stop --no-wait all` has to
	// resolve "all" when the connection deadline is sized.
	b := s.dispatchBudget(&ctlproto.Request{Verb: "stop", Args: []string{"--no-wait", "all"}})
	if b <= minDispatchBudget {
		t.Errorf("stop --no-wait all budget = %v, want above the floor %v", b, minDispatchBudget)
	}
}

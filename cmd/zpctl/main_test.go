package main

import "testing"

func TestIsLongRunningCmd(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		// Waiting for readiness: boot_timeout + probe timeout.
		{[]string{"start", "--wait", "api"}, true},
		{[]string{"start", "api", "--wait"}, true},
		{[]string{"restart", "--wait", "all"}, true},
		// Waiting for services to stop: stop_timeout + grace per
		// filename group.
		{[]string{"stop", "api"}, true},
		{[]string{"stop", "all"}, true},
		{[]string{"restart", "api"}, true},
		{[]string{"update"}, true},
		{[]string{"update", "api"}, true},
		{[]string{"reload", "api"}, true},
		// Everything else answers at once and keeps the deadline, so a
		// wedged daemon cannot hang a status poll.
		{[]string{"start", "api"}, false},
		{[]string{"stop", "--no-wait", "api"}, false}, // answered once the stop is queued
		{[]string{"stop", "api", "--no-wait"}, false},
		{[]string{"shutdown"}, false}, // answered before teardown begins
		{[]string{"status"}, false},
		{[]string{"status", "--wait"}, false},
		{[]string{"reread"}, false},
		{[]string{"signal", "api", "HUP"}, false},
		{[]string{"tail", "api"}, false},
		{[]string{"ready"}, false},
		{[]string{"upgrade"}, true},
		{[]string{"upgrade", "/usr/local/bin/zpinit"}, true},
	}
	for _, c := range cases {
		if got := isLongRunningCmd(c.args); got != c.want {
			t.Errorf("isLongRunningCmd(%v) = %v, want %v", c.args, got, c.want)
		}
	}
}

func TestIsStreamingCmd(t *testing.T) {
	if !isStreamingCmd([]string{"tail", "--follow", "api"}) {
		t.Error("tail --follow should stream")
	}
	if !isStreamingCmd([]string{"tail", "-f", "api"}) {
		t.Error("tail -f should stream")
	}
	if isStreamingCmd([]string{"tail", "api"}) {
		t.Error("plain tail should not stream")
	}
	if isStreamingCmd([]string{"start", "--wait", "api"}) {
		t.Error("start --wait is long-running but not streaming")
	}
}

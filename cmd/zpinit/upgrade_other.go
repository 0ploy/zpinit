//go:build !linux

package main

import (
	"context"
	"log/slog"

	"github.com/0ploy/zpinit/internal/ctlproto"
	"github.com/0ploy/zpinit/internal/handover"
	"github.com/0ploy/zpinit/internal/machine"
	"github.com/0ploy/zpinit/internal/supervisor"
)

// The in-place upgrade leans on /proc, on descriptors surviving execve
// and on how the kernel treats PID 1. The dev build has the verb and
// refuses it.

func (u *upgrader) run(ctx context.Context, req supervisor.UpgradeRequest) *ctlproto.Response {
	return u.refused("not supported on this platform")
}

func takeoverFromEnv(log func(msg string, args ...any)) (handover.FDs, string, bool) {
	return handover.NoFDs(), "", false
}

func runTakeover(log *slog.Logger, opts runOpts, fds handover.FDs, rolledBack string) machine.Outcome {
	return machine.Outcome{Code: 1}
}

func abortTakeover(log *slog.Logger, latch *stopLatch, fds handover.FDs, rolledBack string, cause error) machine.Outcome {
	return machine.Outcome{Code: 1}
}

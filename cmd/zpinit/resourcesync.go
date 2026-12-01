package main

import "github.com/0ploy/zpinit/internal/resources"

// syncResources brings the orchestrator up to the resource watcher's
// latest commit. latest is the watcher's committed snapshot, applied
// the one the orchestrator acts on, apply the dispatch
// (Orchestrator.OnResourceChange).
//
// It exists because a watcher commit can be lost on the way: the
// subscription channel holds one Change and apply blocks for as long as
// a scale-down takes (up to stop_timeout), so a third commit inside
// that window is dropped. Taking each received Change at face value
// left the orchestrator on the second-to-last state until the limits
// moved again, possibly forever. So a receive is only a wake-up: the
// state comes from latest, the dimensions from comparing it with what
// is actually applied, and the loop repeats until the two agree.
//
// apply may decline (supervisor shutting down) or fail; if it leaves
// the applied snapshot short of the target the loop stops rather than
// spin, and the next commit retries.
func syncResources(latest, applied func() resources.Snapshot, apply func(resources.Change)) {
	for {
		target := latest()
		dims := resources.ChangedDimensions(applied(), target)
		if len(dims) == 0 {
			return
		}
		apply(resources.Change{Snapshot: target, Dimensions: dims})
		if len(resources.ChangedDimensions(applied(), target)) != 0 {
			return
		}
	}
}

package service

import (
	"os/exec"
	"sync"
)

// startMu makes a spawn and the restore after it one step. See Start.
var startMu sync.Mutex

// Start starts cmd. Every child that may run under another identity
// (SysProcAttr.Credential) is started through it rather than through
// cmd.Start directly: see restoreDumpable for what would otherwise
// happen to zpinit itself.
//
// It restores on a failed start too. The child switches identity before
// it execs, so a command that then turns out not to exist has already
// flipped the flag.
//
// startMu holds across both, so no restore can land while another
// child is between its identity switch and its exec (cmd.Start returns
// only once its own child is past the exec). Without it, start A's
// restore would make start B's half-switched child, which still shares
// zpinit's memory, attachable by any process of B's uid. Today every
// caller also sits inside reaper.SpawnTracked, whose mutex would do the
// same; Start does not lean on that.
func Start(cmd *exec.Cmd) error {
	startMu.Lock()
	defer startMu.Unlock()
	err := cmd.Start()
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Credential != nil {
		restoreDumpable()
	}
	return err
}

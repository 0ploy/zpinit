package service

import "os/exec"

// Start starts cmd. Every child that may run under another identity
// (SysProcAttr.Credential) is started through it rather than through
// cmd.Start directly: see restoreDumpable for what would otherwise
// happen to zpinit itself.
//
// It restores on a failed start too. The child switches identity before
// it execs, so a command that then turns out not to exist has already
// flipped the flag.
func Start(cmd *exec.Cmd) error {
	err := cmd.Start()
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Credential != nil {
		restoreDumpable()
	}
	return err
}

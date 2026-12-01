// Package handover defines what one zpinit image passes to the next
// across an in-place upgrade (`zpctl upgrade`): the State document and
// the file descriptors that travel through execve with it.
//
// The State is written by the outgoing image and read by the incoming
// one, which may be a different version in either direction (an
// upgrade, a downgrade, or a rollback into the image that wrote it).
// Three rules keep that workable:
//
//   - It is self-contained. The incoming image builds its whole picture
//     from the State and never from the disk, so the pre-flight check
//     (which parses the same bytes in a throwaway child) proves what the
//     real takeover will do.
//   - The configuration travels as TOML text, not as zpinit's internal
//     structs. The config file format already has to stay readable
//     across versions; the structs do not.
//   - Format changes only additively. A change an older reader would
//     misread bumps Format, and a reader refuses a Format it does not
//     know: the upgrade is then turned down in the pre-flight check,
//     with the old image still in charge.
package handover

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/0ploy/zpinit/internal/config"
)

// Format is the State layout this build writes and reads.
const Format = 1

// EnvFDs names the environment variable that tells the incoming image
// which inherited descriptors are which. Its presence is what makes a
// starting zpinit a takeover instead of a boot. It is removed from the
// environment at once and never reaches a child.
const EnvFDs = "ZPINIT_UPGRADE_FDS"

// EnvRollback is set, next to EnvFDs, when the incoming image could not
// take over and exec'd the previous one back. Its value is the reason.
// An image that finds it set must not roll back again.
const EnvRollback = "ZPINIT_UPGRADE_ROLLBACK"

// State is everything the incoming image needs to carry on supervising.
type State struct {
	Format int `json:"format"`
	// FromVersion is the outgoing image's version, for the log and the
	// reply to the operator.
	FromVersion string `json:"from_version"`
	// ConfigDir is where later reloads read from.
	ConfigDir string `json:"config_dir"`
	// Args is the command line zpinit was started with, without the
	// program name. The incoming image is exec'd with the same one, so
	// it has to accept it: a flag it no longer knows is found by the
	// pre-flight check instead of at the takeover.
	Args []string `json:"args"`
	// ControlSocket is the path the control socket is bound at, which
	// can differ from the config text's after an unapplied edit. The
	// incoming image binds the same path so zpctl keeps finding it.
	ControlSocket string `json:"control_socket"`
	// Config is the text the running configuration was parsed from.
	Config config.Source `json:"config"`
	// ContainerEnv is the environment zpinit was started with;
	// ScriptEnv is what entrypoint.d added or changed at boot. The
	// scripts never run again, so their result has to travel.
	ContainerEnv map[string]string `json:"container_env"`
	ScriptEnv    map[string]string `json:"script_env"`
	Runners      []Runner          `json:"runners"`
}

// Runner is one service instance (a replica, for replicated services).
type Runner struct {
	// File and Index identify the instance: the service file's basename
	// and the replica index (0 for an unreplicated service).
	File  string `json:"file"`
	Index int    `json:"index"`
	// Name is the display name, for log lines only.
	Name string `json:"name"`
	// State is the supervisor state: pending, running, backoff,
	// stopped or fatal. An instance is never handed over mid-stop.
	State string `json:"state"`
	// PID is the live child for a running instance, else 0.
	PID int `json:"pid,omitempty"`
	// Pdeathsig is whether that child would be killed by the upgrade
	// itself. The outgoing image refuses to upgrade over such a child,
	// so the incoming one only ever sees false.
	Pdeathsig       bool          `json:"pdeathsig,omitempty"`
	UpSince         time.Time     `json:"up_since,omitzero"`
	Crashes         int           `json:"crashes,omitempty"`
	NextDelay       time.Duration `json:"next_delay,omitempty"`
	TotalSpawns     int           `json:"total_spawns,omitempty"`
	Ready           bool          `json:"ready,omitempty"`
	StoppedManually bool          `json:"stopped_manually,omitempty"`
	LastExit        Exit          `json:"last_exit,omitzero"`
	LastTerminal    Terminal      `json:"last_terminal,omitzero"`
}

// Exit is the last reaped exit of an instance.
type Exit struct {
	PID       int  `json:"pid,omitempty"`
	ExitCode  int  `json:"exit_code,omitempty"`
	Signal    int  `json:"signal,omitempty"`
	Signaled  bool `json:"signaled,omitempty"`
	OOMKilled bool `json:"oom_killed,omitempty"`
}

// Terminal is an instance's most recent transition into a terminal
// state and whether an operator caused it.
type Terminal struct {
	State  string `json:"state,omitempty"`
	Manual bool   `json:"manual,omitempty"`
	Valid  bool   `json:"valid,omitempty"`
}

// Marshal encodes the State, stamping the current Format.
func (s *State) Marshal() ([]byte, error) {
	s.Format = Format
	return json.Marshal(s)
}

// Unmarshal decodes a State and refuses a Format this build does not
// understand.
func Unmarshal(data []byte) (*State, error) {
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("decode upgrade state: %w", err)
	}
	if s.Format != Format {
		return nil, fmt.Errorf("upgrade state has format %d; this zpinit understands format %d", s.Format, Format)
	}
	return &s, nil
}

// FDs are the descriptors that cross execve with the State. A field is
// -1 when the descriptor is absent.
type FDs struct {
	// State is the State document, readable from offset 0.
	State int
	// Rollback is the outgoing image's own binary, open for reading:
	// what the incoming image execs when it cannot take over.
	Rollback int
	// Lock is the instance lock (see cmd/zpinit/lock.go). Passing the
	// open descriptor keeps the lock held without a gap in which a
	// second zpinit could take it.
	Lock int
	// Reply is the control connection of the `zpctl upgrade` that asked
	// for this. Whichever image ends up in charge answers on it.
	Reply int
	// Listener is the bound, listening control socket. The incoming
	// image adopts it instead of binding a new one, so the socket never
	// stops accepting and nothing is created on disk during the switch.
	Listener int
}

// RawFD returns f's descriptor number without changing anything about
// the file. os.File.Fd returns the same number but first puts the
// descriptor into blocking mode, and that mode belongs to the open
// file, not to the descriptor: for a duplicate of a socket it is the
// socket's own. A listener switched that way keeps accepting, but an
// Accept in flight no longer notices Close, so an upgrade that is
// called off after taking the number would leave the control socket
// unable to shut down.
func RawFD(f *os.File) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return -1, err
	}
	n := -1
	if err := rc.Control(func(fd uintptr) { n = int(fd) }); err != nil {
		return -1, err
	}
	return n, nil
}

// NoFDs is an FDs with every descriptor absent.
func NoFDs() FDs { return FDs{State: -1, Rollback: -1, Lock: -1, Reply: -1, Listener: -1} }

// Env renders the descriptors as the value of EnvFDs.
func (f FDs) Env() string {
	return fmt.Sprintf("state=%d,rollback=%d,lock=%d,reply=%d,listener=%d", f.State, f.Rollback, f.Lock, f.Reply, f.Listener)
}

// All lists the descriptors that are present.
func (f FDs) All() []int {
	var out []int
	for _, fd := range []int{f.State, f.Rollback, f.Lock, f.Reply, f.Listener} {
		if fd >= 0 {
			out = append(out, fd)
		}
	}
	return out
}

// ParseFDs reads an EnvFDs value. Unknown keys are ignored so a later
// version can add one; a State descriptor is required, and none may be
// one of the standard streams.
func ParseFDs(v string) (FDs, error) {
	f := NoFDs()
	for _, kv := range strings.Split(v, ",") {
		k, val, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if !ok {
			return NoFDs(), fmt.Errorf("%s: malformed entry %q", EnvFDs, kv)
		}
		n, err := strconv.Atoi(val)
		if err != nil {
			return NoFDs(), fmt.Errorf("%s: %s=%q is not a number", EnvFDs, k, val)
		}
		if n >= 0 && n <= 2 {
			return NoFDs(), fmt.Errorf("%s: %s=%d is a standard stream", EnvFDs, k, n)
		}
		if n < 0 {
			n = -1
		}
		switch k {
		case "state":
			f.State = n
		case "rollback":
			f.Rollback = n
		case "lock":
			f.Lock = n
		case "reply":
			f.Reply = n
		case "listener":
			f.Listener = n
		}
	}
	if f.State < 0 {
		return NoFDs(), fmt.Errorf("%s: no state descriptor", EnvFDs)
	}
	return f, nil
}

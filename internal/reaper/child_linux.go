//go:build linux

package reaper

import (
	"bytes"
	"os"
	"strconv"
)

// isOwnChild reports whether pid is a direct child of this process,
// alive or a zombie. /proc/<pid>/stat is "pid (comm) state ppid ...";
// comm may itself contain spaces and parentheses, so the fields are
// counted from the last ')'.
func isOwnChild(pid int) bool {
	if pid <= 0 {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return false
	}
	f := bytes.Fields(b[i+1:])
	if len(f) < 2 {
		return false
	}
	ppid, err := strconv.Atoi(string(f[1]))
	return err == nil && ppid == os.Getpid()
}

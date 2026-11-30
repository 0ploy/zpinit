package supervisor

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/ctlproto"
)

// maxCatFileSize caps how much of one service file `cat` reads into
// PID 1's memory. Service files are a few hundred bytes in practice;
// anything past this is not a config an operator wants on a terminal.
const maxCatFileSize = 1 << 20

// cmdCat prints the on-disk source of one or more services, each file
// preceded by a "# PATH" header line (the `systemctl cat` shape). Like
// cmdResolve it scans the services dir fresh instead of consulting the
// running runners, so it also shows services parked with the
// `.disabled` convention and files the loader skipped over a parse
// error, which is exactly when an operator wants to look at them.
//
// It shows what is on disk NOW, not what the running service was
// started from: after an edit without `zpctl update` the two differ,
// and `zpctl reread` is the verb that says so.
//
// A name that resolves to several files (a live foo.toml next to a
// stale foo.toml.disabled) prints all of them: unlike `resolve`, whose
// consumer needs exactly one path, a human reading the output is best
// served by seeing the conflict.
func (s *ControlServer) cmdCat(args []string) *ctlproto.Response {
	if len(args) == 0 {
		return errResp("usage: cat NAME...")
	}
	files, err := config.ScanServiceFiles(s.orch.configDir())
	if err != nil {
		return errResp("cat: " + err.Error())
	}
	var body []string
	for _, name := range args {
		if base, _, isReplica := strings.Cut(name, "/"); isReplica {
			return errResp(fmt.Sprintf("cat takes a service name, not a replica: every replica of %s shares one file (cat %s)", base, base))
		}
		found := false
		for _, f := range files {
			if f.Name != name {
				continue
			}
			found = true
			lines, err := readConfigLines(f.Path)
			if err != nil {
				return errResp("cat: " + err.Error())
			}
			if len(body) > 0 {
				body = append(body, "")
			}
			header := "# " + f.Path
			if !f.Enabled {
				header += " (disabled)"
			}
			body = append(body, header)
			body = append(body, lines...)
		}
		if !found {
			return &ctlproto.Response{Code: ctlproto.CodeUnknownService, Msg: "unknown service: " + name}
		}
	}
	return okBody("ok", body)
}

// readConfigLines reads a service file and splits it into wire-safe
// body lines. It follows symlinks on purpose, unlike the log-file
// reads: the loader does too, and symlinked service files are a normal
// deployment shape (a Kubernetes ConfigMap mount is all symlinks). The
// regular-file check still rejects FIFOs and devices that would hang
// or flood the read. Lines longer than maxFollowChunk are split, as
// in the follow stream, because the client treats a wire line over
// ctlproto.MaxLineLen as a protocol failure.
func readConfigLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", path)
	}
	buf, err := io.ReadAll(io.LimitReader(f, maxCatFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(buf) > maxCatFileSize {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxCatFileSize)
	}
	text := strings.TrimRight(string(buf), "\n")
	if text == "" {
		return nil, nil
	}
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		for len(line) > maxFollowChunk {
			out = append(out, line[:maxFollowChunk])
			line = line[maxFollowChunk:]
		}
		out = append(out, line)
	}
	return out, nil
}

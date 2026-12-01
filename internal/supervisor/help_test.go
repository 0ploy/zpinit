package supervisor

import (
	"strings"
	"testing"
)

// The daemon's help verb answers clients that talk to the socket
// directly. It serves the shared command reference; every body line
// must survive the wire framing unchanged, where a lone "." would end
// the body early.
func TestCmdHelp(t *testing.T) {
	resp := (&ControlServer{}).cmdHelp()
	if resp.Code != 0 {
		t.Fatalf("help code = %d, want 0", resp.Code)
	}
	body := strings.Join(resp.Body, "\n")
	for _, want := range []string{"Services:", "Inspect:", "Configuration:", "Supervisor:", "Targets: ", "Exit codes: ", "  shutdown ", "  reread "} {
		if !strings.Contains(body, want) {
			t.Errorf("help body does not contain %q", want)
		}
	}
	// zpctl's own options and its supervisord target translation are
	// client-side; the daemon must not advertise them.
	for _, reject := range []string{"--socket", "--color", "NAME:NAME_N"} {
		if strings.Contains(body, reject) {
			t.Errorf("daemon help mentions client-only %q", reject)
		}
	}
	for _, line := range resp.Body {
		if line == "." || strings.ContainsAny(line, "\r\n") {
			t.Errorf("line is not wire-safe: %q", line)
		}
	}
}

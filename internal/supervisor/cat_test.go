package supervisor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0ploy/zpinit/internal/config"
	"github.com/0ploy/zpinit/internal/ctlproto"
)

func catFixture(t *testing.T, files map[string]string) (*ControlServer, string) {
	t.Helper()
	root := t.TempDir()
	sdir := filepath.Join(root, "services")
	if err := os.MkdirAll(sdir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(sdir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	o := &Orchestrator{log: testLog(), cfg: &config.Config{Dir: root, Globals: config.Globals{ExitCodeFrom: "default"}}}
	return &ControlServer{orch: o, log: testLog()}, sdir
}

func TestCmdCat(t *testing.T) {
	s, _ := catFixture(t, map[string]string{
		"10_redis.toml":           "command = [\"redis\"]\r\n\n[env]\nA = \"b\"\n",
		"20_worker.toml.disabled": "command = [\"w\"]",
		"30_broken.toml":          "command = [",
	})

	resp := s.cmdCat([]string{"redis"})
	if resp.Code != 0 || len(resp.Body) != 5 {
		t.Fatalf("cat redis: code=%d msg=%s body=%q", resp.Code, resp.Msg, resp.Body)
	}
	if !strings.HasPrefix(resp.Body[0], "# /") || !strings.HasSuffix(resp.Body[0], "/services/10_redis.toml") {
		t.Errorf("cat redis header = %q, want \"# <abs path>\"", resp.Body[0])
	}
	want := []string{`command = ["redis"]`, "", "[env]", `A = "b"`}
	if strings.Join(resp.Body[1:], "\n") != strings.Join(want, "\n") {
		t.Errorf("cat redis content = %q, want %q", resp.Body[1:], want)
	}

	// A disabled service is still printed, and marked.
	resp = s.cmdCat([]string{"worker"})
	if resp.Code != 0 || len(resp.Body) != 2 || !strings.HasSuffix(resp.Body[0], "20_worker.toml.disabled (disabled)") {
		t.Errorf("cat worker: code=%d body=%q", resp.Code, resp.Body)
	}

	// A file the loader would skip over a parse error is printed too.
	resp = s.cmdCat([]string{"broken"})
	if resp.Code != 0 || len(resp.Body) != 2 || resp.Body[1] != "command = [" {
		t.Errorf("cat broken: code=%d body=%q", resp.Code, resp.Body)
	}

	// Several names: files in argument order, separated by a blank line.
	resp = s.cmdCat([]string{"worker", "redis"})
	if resp.Code != 0 || len(resp.Body) != 8 || resp.Body[2] != "" || !strings.HasSuffix(resp.Body[3], "10_redis.toml") {
		t.Errorf("cat worker redis: code=%d body=%q", resp.Code, resp.Body)
	}

	if resp = s.cmdCat([]string{"redis", "ghost"}); resp.Code != ctlproto.CodeUnknownService || len(resp.Body) != 0 {
		t.Errorf("cat redis ghost: code=%d body=%q, want code 3 and no body", resp.Code, resp.Body)
	}
	if resp = s.cmdCat([]string{"redis/0"}); resp.Code != ctlproto.CodeFailed || !strings.Contains(resp.Msg, "not a replica") {
		t.Errorf("cat redis/0: code=%d msg=%q", resp.Code, resp.Msg)
	}
	if resp = s.cmdCat(nil); resp.Code != ctlproto.CodeFailed {
		t.Errorf("cat with no args: code=%d, want usage error", resp.Code)
	}
}

func TestCmdCatAmbiguousNamePrintsEveryFile(t *testing.T) {
	s, _ := catFixture(t, map[string]string{
		"10_api.toml":          `command = ["new"]`,
		"10_api.toml.disabled": `command = ["old"]`,
	})
	resp := s.cmdCat([]string{"api"})
	if resp.Code != 0 || len(resp.Body) != 5 {
		t.Fatalf("cat api: code=%d body=%q", resp.Code, resp.Body)
	}
	joined := strings.Join(resp.Body, "\n")
	if !strings.Contains(joined, `["new"]`) || !strings.Contains(joined, `["old"]`) || !strings.Contains(joined, "(disabled)") {
		t.Errorf("cat api body = %q", resp.Body)
	}
}

func TestCmdCatFollowsSymlinkRejectsOversizedAndSplitsLongLines(t *testing.T) {
	s, sdir := catFixture(t, map[string]string{
		"20_long.toml": "x = \"" + strings.Repeat("a", 2*maxFollowChunk) + "\"\n",
		"30_huge.toml": strings.Repeat("# pad\n", maxCatFileSize/6+1),
	})
	// Symlinked service files are a normal shape (ConfigMap mounts).
	target := filepath.Join(t.TempDir(), "real.toml")
	if err := os.WriteFile(target, []byte(`command = ["linked"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(sdir, "10_linked.toml")); err != nil {
		t.Fatal(err)
	}
	resp := s.cmdCat([]string{"linked"})
	if resp.Code != 0 || len(resp.Body) != 2 || resp.Body[1] != `command = ["linked"]` {
		t.Errorf("cat linked: code=%d msg=%q body=%q", resp.Code, resp.Msg, resp.Body)
	}

	resp = s.cmdCat([]string{"long"})
	if resp.Code != 0 || len(resp.Body) != 4 {
		t.Fatalf("cat long: code=%d, %d body lines, want header + 3 chunks", resp.Code, len(resp.Body))
	}
	for _, l := range resp.Body {
		if len(l) > maxFollowChunk {
			t.Errorf("body line of %d bytes exceeds the %d chunk cap", len(l), maxFollowChunk)
		}
	}

	if resp = s.cmdCat([]string{"huge"}); resp.Code != ctlproto.CodeFailed || !strings.Contains(resp.Msg, "larger than") {
		t.Errorf("cat huge: code=%d msg=%q, want size refusal", resp.Code, resp.Msg)
	}
}

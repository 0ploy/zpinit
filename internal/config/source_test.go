package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeSourceFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"zpinit.toml": `
default_stop_timeout = "7s"
[env]
FLEET = "yes"
[log]
dir = "/var/log/app"
`,
		"services/10_db.toml":              "command = [\"db\"]\nstop_signal = \"INT\"\n",
		"services/20_web.toml":             "name = \"web\"\ncommand = [\"web\"]\nreplicas = 3\n",
		"services/30_broken.toml":          "command = [\"x\"]\nno_such_key = 1\n",
		"services/40_parked.toml.disabled": "command = [\"parked\"]\n",
		"services/.50_hidden.toml":         "command = [\"hidden\"]\n",
		"services/notes.txt":               "not a service\n",
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Load is ReadSource then LoadSource, so a Config parsed from a Source
// that went through JSON (the upgrade state) is the Config the disk
// gave, with nothing read from disk the second time.
func TestLoadSourceMatchesLoad(t *testing.T) {
	dir := writeSourceFixture(t)
	want, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Services) != 2 || len(want.SkippedFiles) != 1 {
		t.Fatalf("fixture: %d services, %d skipped; want 2 and 1", len(want.Services), len(want.SkippedFiles))
	}

	src, err := ReadSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := src.Services["40_parked.toml.disabled"]; ok || len(src.Services) != 3 {
		t.Errorf("source services = %v; want the three loadable files", keys(src.Services))
	}
	blob, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	var back Source
	if err := json.Unmarshal(blob, &back); err != nil {
		t.Fatal(err)
	}

	// The directory is gone: LoadSource may not need it.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSource(dir, &back)
	if err != nil {
		t.Fatal(err)
	}
	if got.Dir != dir {
		t.Errorf("Dir = %q, want %q", got.Dir, dir)
	}
	if !reflect.DeepEqual(got.Globals, want.Globals) {
		t.Errorf("globals differ:\n got %+v\nwant %+v", got.Globals, want.Globals)
	}
	if !reflect.DeepEqual(got.Services, want.Services) {
		t.Errorf("services differ:\n got %+v\nwant %+v", got.Services, want.Services)
	}
	if len(got.SkippedFiles) != 1 || got.SkippedFiles[0].File != "30_broken.toml" ||
		got.SkippedFiles[0].Err.Error() != want.SkippedFiles[0].Err.Error() {
		t.Errorf("skipped = %v, want %v", got.SkippedFiles, want.SkippedFiles)
	}
}

func TestReadSourceWithoutFiles(t *testing.T) {
	dir := t.TempDir()
	src, err := ReadSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	if src.HasGlobals || len(src.Services) != 0 {
		t.Errorf("empty dir gave %+v", src)
	}
	cfg, err := LoadSource(dir, src)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Globals.ControlSocket == "" || len(cfg.Services) != 0 {
		t.Errorf("empty source: %+v; want defaults and no services", cfg.Globals)
	}
	if _, err := ReadSource(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing directory read as a source")
	}
}

// A service file that cannot be read is skipped like one that cannot
// be parsed: it does not take the other services with it.
func TestUnreadableServiceFileIsSkipped(t *testing.T) {
	src := &Source{
		Services:   map[string]string{"10_ok.toml": "command = [\"ok\"]\n"},
		Unreadable: map[string]string{"20_locked.toml": "open 20_locked.toml: permission denied"},
	}
	cfg, err := LoadSource("/etc/zpinit", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Services) != 1 || cfg.Services[0].Filename != "10_ok.toml" {
		t.Errorf("services = %+v", cfg.Services)
	}
	if len(cfg.SkippedFiles) != 1 || cfg.SkippedFiles[0].File != "20_locked.toml" ||
		!strings.Contains(cfg.SkippedFiles[0].Err.Error(), "permission denied") {
		t.Errorf("skipped = %+v", cfg.SkippedFiles)
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

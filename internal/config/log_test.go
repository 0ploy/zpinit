package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoad_LogDefaultsWithoutGlobals(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "services", "app.toml"), `command = ["app"]`)
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.Services[0].Log
	if l.Stdout != LogInherit || l.Stderr != LogInherit {
		t.Errorf("destinations = %q/%q, want inherit/inherit", l.Stdout, l.Stderr)
	}
	if l.RotateSize() != DefaultLogMaxSize.Bytes() || l.RotateBackups() != DefaultLogBackups {
		t.Errorf("rotation = %d/%d, want the defaults", l.RotateSize(), l.RotateBackups())
	}
}

func TestLoad_LogDirGivesEveryServiceAFile(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "zpinit.toml"), `
[log]
dir = "/var/log/zpinit"
max_size = "10MiB"
max_age = "24h"
backups = 3
compress = true
`)
	write(t, filepath.Join(dir, "services", "10_plain.toml"), `command = ["a"]`)
	write(t, filepath.Join(dir, "services", "20_own.toml"), `
command = ["b"]
[log]
stdout = "/srv/own.log"
stderr = "stdout"
max_size = 0
`)
	write(t, filepath.Join(dir, "services", "30_optout.toml"), `
command = ["c"]
[log]
stdout = "inherit"
stderr = "inherit"
backups = 0
max_age = 0
compress = false
`)
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Services) != 3 {
		t.Fatalf("services = %d, skipped = %v", len(cfg.Services), cfg.SkippedFiles)
	}
	plain, own, optout := cfg.Services[0].Log, cfg.Services[1].Log, cfg.Services[2].Log

	if plain.Stdout != "/var/log/zpinit/plain.log" || plain.Stderr != "/var/log/zpinit/plain.err.log" {
		t.Errorf("plain = %q/%q", plain.Stdout, plain.Stderr)
	}
	if plain.RotateSize() != 10*1024*1024 || plain.RotateBackups() != 3 {
		t.Errorf("plain rotation = %d/%d, want the globals", plain.RotateSize(), plain.RotateBackups())
	}
	if own.Stdout != "/srv/own.log" || own.Stderr != LogStdout {
		t.Errorf("own = %q/%q", own.Stdout, own.Stderr)
	}
	if own.RotateSize() != 0 || own.RotateBackups() != 3 {
		t.Errorf("own rotation = %d/%d, want 0 (off) and the global backups", own.RotateSize(), own.RotateBackups())
	}
	if optout.Stdout != LogInherit || optout.Stderr != LogInherit {
		t.Errorf("explicit inherit must beat [log].dir, got %q/%q", optout.Stdout, optout.Stderr)
	}
	if plain.RotateAge() != 24*time.Hour || !plain.RotateCompress() {
		t.Errorf("plain age/compress = %v/%v, want the globals", plain.RotateAge(), plain.RotateCompress())
	}
	if optout.RotateAge() != 0 || optout.RotateCompress() {
		t.Errorf("explicit max_age = 0 / compress = false lost, got %v/%v", optout.RotateAge(), optout.RotateCompress())
	}
	if optout.RotateBackups() != 0 {
		t.Errorf("explicit backups = 0 lost, got %d", optout.RotateBackups())
	}
}

func TestLoad_GlobalStderrFollowsStdout(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "zpinit.toml"), `
[log]
dir = "/var/log/zpinit"
stderr = "stdout"
`)
	write(t, filepath.Join(dir, "services", "app.toml"), `command = ["app"]`)
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.Services[0].Log
	if l.Stdout != "/var/log/zpinit/app.log" || l.Stderr != LogStdout {
		t.Errorf("got %q/%q", l.Stdout, l.Stderr)
	}
}

func TestLoad_LogValidation(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"stdout keyword on stdout": {`stdout = "stdout"`, "only valid for [log].stderr"},
		"relative stdout":          {`stdout = "app.log"`, "must be 'inherit' or an absolute path"},
		"relative stderr":          {`stderr = "app.err"`, "must be 'inherit', 'stdout', or an absolute path"},
		"negative backups":         {`backups = -1`, "[log].backups must be between"},
		"negative max_age":         {`max_age = "-1h"`, "[log].max_age must be >= 0"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "services", "app.toml"), "command = [\"app\"]\n[log]\n"+tc.body+"\n")
			if got := loadExpectSkip(t, dir); !strings.Contains(got, tc.want) {
				t.Errorf("error %q does not mention %q", got, tc.want)
			}
		})
	}
}

func TestLoad_GlobalLogValidation(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"relative dir":     {`dir = "logs"`, "[log].dir"},
		"stderr path":      {`stderr = "/x.log"`, "[log].stderr in zpinit.toml"},
		"too many backups": {`backups = 5000`, "[log].backups"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "zpinit.toml"), "[log]\n"+tc.body+"\n")
			_, err := Load(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want mention of %q", err, tc.want)
			}
		})
	}
}

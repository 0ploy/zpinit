//go:build !linux

package service

// restoreDumpable is Linux-only: see dumpable_linux.go.
func restoreDumpable() {}

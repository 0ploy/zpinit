//go:build linux && !amd64 && !arm64

package handover

// sysMemfdCreate is unknown on this architecture; NewBlob falls back to
// an unlinked temporary file.
const sysMemfdCreate = 0

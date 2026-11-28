//go:build unix

package browserhost

import (
	"path/filepath"
	"testing"
)

func TestEndpointNamesUnix(t *testing.T) {
	dir := t.TempDir()
	if got := SharedSocket(dir); got != filepath.Join(dir, "hub.sock") {
		t.Fatalf("SharedSocket = %q", got)
	}
	if got := ViewSocket(dir, "abc"); got != filepath.Join(dir, "abc.sock") {
		t.Fatalf("ViewSocket = %q", got)
	}
}

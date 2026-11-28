//go:build windows

package browser

import (
	"os"
	"testing"
)

func TestDefaultExecutablePathExists(t *testing.T) {
	path := defaultExecutablePath()
	if path == "" {
		t.Skip("no Chrome or Edge installation found")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.IsDir() {
		t.Fatalf("%s is a directory", path)
	}
}

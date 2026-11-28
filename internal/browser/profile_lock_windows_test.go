//go:build windows

package browser

import (
	"path/filepath"
	"testing"
)

func TestProfileLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.lock")
	first, err := acquireProfileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acquireProfileLock(path); err == nil {
		t.Fatal("second profile lock succeeded")
	}
	if err := releaseProfileLock(first); err != nil {
		t.Fatal(err)
	}
	second, err := acquireProfileLock(path)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	if err := releaseProfileLock(second); err != nil {
		t.Fatal(err)
	}
}

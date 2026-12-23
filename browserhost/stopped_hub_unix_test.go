//go:build unix

package browserhost

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/getan/kitty-browse/internal/transport"
)

func TestStoppedHubInspectionRespectsOwnerLock(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	opts := SharedOptions{RuntimeDir: dir}
	unlock, err := transport.Lock(filepath.Join(dir, "hub.lock"))
	if err != nil {
		t.Fatal(err)
	}
	called := false
	id := ViewID("session", "browser")
	if err := WithStoppedSharedHub(context.Background(), opts, id, func() error { called = true; return nil }); err == nil || called {
		t.Fatal("a live owner lock was treated as a stopped hub")
	}
	unlock()
	if err := WithStoppedSharedHub(context.Background(), opts, id, func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("stopped hub was not inspected: %v", err)
	}
	called = false
	if err := os.WriteFile(ViewSocket(dir, id), []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WithStoppedSharedHub(context.Background(), opts, id, func() error { called = true; return nil }); err == nil || called {
		t.Fatal("an untrusted endpoint was treated as an absent view")
	}
}

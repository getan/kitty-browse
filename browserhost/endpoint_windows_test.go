//go:build windows

package browserhost

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getan/kitty-browse/internal/transport"
)

func TestEndpointNamesWindows(t *testing.T) {
	dir := t.TempDir()
	hub := SharedSocket(dir)
	if !strings.HasPrefix(hub, `\\.\pipe\golder-hub-`) {
		t.Fatalf("SharedSocket = %q", hub)
	}
	if hub != SharedSocket(dir) {
		t.Fatal("SharedSocket is not stable")
	}
	view := ViewSocket(dir, "abc")
	if !strings.HasPrefix(view, `\\.\pipe\golder-view-`) {
		t.Fatalf("ViewSocket = %q", view)
	}
	if view == SharedSocket(dir) {
		t.Fatal("view and hub endpoints collide")
	}
}

func TestEnsureEndpointAvailableMissingPipe(t *testing.T) {
	endpoint := fmt.Sprintf(`\\.\pipe\golder-missing-%d-%d`, os.Getpid(), time.Now().UnixNano())
	if err := ensureEndpointAvailable(context.Background(), endpoint); err != nil {
		t.Fatal(err)
	}
}

func TestSharedTokenRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.auth")
	if err := writeSharedToken(path, "secret-token"); err != nil {
		t.Fatal(err)
	}
	got, err := readSharedToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "secret-token" {
		t.Fatalf("token = %q", got)
	}
}

func TestSecureSharedDirWindows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := secureSharedDir(dir); err != nil {
		t.Fatal(err)
	}
}

func TestSharedCallOverPipe(t *testing.T) {
	endpoint := fmt.Sprintf(`\\.\pipe\golder-shared-call-%d-%d`, os.Getpid(), time.Now().UnixNano())
	listener, cleanup, err := transport.Listen(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" {
			http.Error(w, "unauthorized", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = cleanup()
	})

	raw, err := sharedCall(context.Background(), endpoint, "key", "/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"ok":true}` {
		t.Fatalf("response = %s", raw)
	}
}

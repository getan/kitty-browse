//go:build windows

package transport

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func testPipe(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf(`\\.\pipe\golder-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
}

func TestNamedPipeHTTP(t *testing.T) {
	endpoint := testPipe(t)
	listener, cleanup, err := Listen(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = cleanup()
	})

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return Dial(ctx, endpoint)
		},
	}}
	resp, err := client.Get("http://pipe/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}
}

func TestLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.lock")
	release, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(path); err == nil {
		t.Fatal("second lock succeeded")
	}
	release()
	release, err = Lock(path)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	release()
}

func TestValidate(t *testing.T) {
	if err := Validate(testPipe(t)); err != nil {
		t.Fatal(err)
	}
	if err := Validate(`C:\tmp\control.sock`); err == nil {
		t.Fatal("filesystem path accepted as pipe")
	}
}

func TestTokenDefaultOwnerAvailable(t *testing.T) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	if owner, err := tokenDefaultOwner(token); err != nil || owner == nil {
		t.Fatal("token default owner unavailable")
	}
}

//go:build unix

package browserhost

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// This exercises the real owner heartbeat and stop protocol without a PTY or
// Chromium. The short, private socket directory is removed after the test.
func TestPaneStopOwnerWire(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".bu"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Skipf("short test runtime unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	opts := SharedOptions{StateDir: filepath.Join(root, "s"), RuntimeDir: filepath.Join(root, "r")}
	for _, dir := range []string{opts.StateDir, opts.RuntimeDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(opts.StateDir, "hub.auth"), []byte("master"), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", SharedSocket(opts.RuntimeDir))
	if err != nil {
		t.Skipf("Unix sockets unavailable: %v", err)
	}
	if err := os.Chmod(SharedSocket(opts.RuntimeDir), 0o600); err != nil {
		t.Fatal(err)
	}
	id := ViewID("session", "pane")
	host := fakeSessionHost("browser-a")
	t.Cleanup(func() { _ = host.Close() })
	s := &sharedServer{token: "master", epoch: "hub-a", records: map[string]sharedRecord{
		id: {view: host, key: "operator", owners: map[string]sharedOwner{
			"pane-key": {seen: time.Now(), label: "pane"},
			"gui-key":  {seen: time.Now(), label: "gui"},
		}},
	}}
	server := &http.Server{Handler: s}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v := &RemoteView{id: id, BrowserID: "browser-a", HubEpoch: "hub-a", OwnerLabel: "pane", hub: SharedSocket(opts.RuntimeDir), ownerKey: "pane-key"}
	stop, requested := v.KeepAlivePane(ctx)
	defer stop()
	if state, err := RequestSharedPaneStop(ctx, opts, id, v.BrowserID, v.HubEpoch, v.OwnerLabel); err != nil || state != "requested" {
		t.Fatalf("request = %s %v", state, err)
	}
	select {
	case <-requested:
	case <-ctx.Done():
		t.Fatal("owner did not receive its stop request")
	}
	if state, err := v.Release(ctx); err != nil || state != "detached" {
		t.Fatalf("owner release = %s %v", state, err)
	}
	if state, owner, err := InspectSharedOwner(ctx, opts, id, v.BrowserID, v.HubEpoch, v.OwnerLabel); err != nil || state != "live" || owner != "absent" {
		t.Fatalf("co-owned view = %s %s %v", state, owner, err)
	}
	if state, err := AckSharedPaneStop(ctx, opts, id, v.BrowserID, v.HubEpoch, v.OwnerLabel); err != nil || state != "acknowledged" {
		t.Fatalf("exit acknowledgment = %s %v", state, err)
	}
	select {
	case <-host.done:
		t.Fatal("pane release closed the co-owner's view")
	default:
	}
}

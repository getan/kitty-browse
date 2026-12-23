//go:build unix

package browserhost

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Opt-in only: launches the installed Chromium with a private temporary
// profile. No personal browser/profile, site account, or external URL is used.
func TestSharedOwnerLifecycleIntegration(t *testing.T) {
	if os.Getenv("KITTY_BROWSE_TEST_HUB") != "1" {
		t.Skip("set KITTY_BROWSE_TEST_HUB=1 to exercise temporary Chromium views")
	}
	chrome := hostChrome(t)
	dir, err := filepath.Abs(filepath.Join("..", ".bi"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Skipf("short test runtime is unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	// Isolate environment-derived auxiliary state as well as the profile.
	t.Setenv("HOME", dir)
	opts := SharedOptions{StateDir: filepath.Join(dir, "state"), RuntimeDir: filepath.Join(dir, "run"), IdleTimeout: 100 * time.Millisecond}
	opts.Browser = DefaultOptions()
	opts.Browser.Chrome = chrome
	opts.Browser.ProfileDir = filepath.Join(dir, "profile")
	if len(ViewSocket(opts.RuntimeDir, ViewID("session-a", "one"))) > 103 {
		t.Skip("workspace path exceeds the Unix socket limit")
	}
	ownerCtx, stopOwner := context.WithCancel(context.Background())
	done := make(chan struct{})
	var hubErr error
	go func() { hubErr = ServeShared(ownerCtx, opts); close(done) }()
	t.Cleanup(func() {
		stopOwner()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("temporary browser hub did not exit")
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for !SharedReady(ctx, opts.RuntimeDir) {
		select {
		case <-done:
			t.Fatalf("hub failed to start: %v", hubErr)
		case <-ctx.Done():
			t.Fatal("hub did not become ready")
		case <-time.After(25 * time.Millisecond):
		}
	}
	aID, bID := ViewID("session-a", "one"), ViewID("session-b", "two")
	a, err := OpenSharedOwned(ctx, opts, aID, "about:blank", "owner-a")
	if err != nil {
		t.Fatal(err)
	}
	a2, err := OpenSharedOwned(ctx, opts, aID, "about:blank", "owner-a2")
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenSharedOwned(ctx, opts, bID, "about:blank", "owner-b")
	if err != nil {
		t.Fatal(err)
	}
	if a.BrowserID != a2.BrowserID || a.BrowserID == b.BrowserID {
		t.Fatal("view/owner isolation was not preserved")
	}
	if state, err := a.Release(ctx); err != nil || state != "detached" {
		t.Fatalf("first owner release = %s %v", state, err)
	}
	if state, err := InspectShared(ctx, opts, aID, a.BrowserID, a.HubEpoch); err != nil || state != "live" {
		t.Fatalf("co-owner view = %s %v", state, err)
	}
	if err := integrationOperatorAction(ctx, a2, "interaction.pause"); err != nil {
		t.Fatal(err)
	}
	if state, err := a2.Release(ctx); err != nil || state != "protected" {
		t.Fatalf("paused owner release = %s %v", state, err)
	}
	if state, err := InspectShared(ctx, opts, aID, a.BrowserID, a.HubEpoch); err != nil || state != "protected" {
		t.Fatalf("paused view = %s %v", state, err)
	}
	attachment, err := ReconnectShared(ctx, opts, aID)
	if err != nil {
		t.Fatal(err)
	}
	if err := integrationOperatorAction(ctx, attachment, "quit"); err != nil {
		t.Fatal(err)
	}
	integrationWaitAbsent(t, ctx, opts, aID, a.BrowserID, a.HubEpoch)
	if state, err := InspectShared(ctx, opts, bID, b.BrowserID, b.HubEpoch); err != nil || state != "live" {
		t.Fatalf("other view changed: %s %v", state, err)
	}
	if state, err := b.Release(ctx); err != nil || state != "closing" {
		t.Fatalf("last owner release = %s %v", state, err)
	}
	integrationWaitAbsent(t, ctx, opts, bID, b.BrowserID, b.HubEpoch)
	select {
	case <-done:
		if hubErr != nil {
			t.Fatal(hubErr)
		}
	case <-ctx.Done():
		t.Fatal("last view did not release the idle hub")
	}
}

func integrationOperatorAction(ctx context.Context, view *RemoteView, action string) error {
	raw, _ := json.Marshal(map[string]any{"id": "integration", "action": action, "params": map[string]any{}, "target": map[string]string{"browserId": view.BrowserID}})
	response, err := view.OperatorAction(ctx, raw)
	if err != nil {
		return err
	}
	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(response, &result); err != nil {
		return err
	}
	if !result.OK {
		return fmt.Errorf("operator %s was not accepted", action)
	}
	return nil
}

func integrationWaitAbsent(t *testing.T, ctx context.Context, opts SharedOptions, id, browserID, epoch string) {
	t.Helper()
	for {
		state, err := InspectShared(ctx, opts, id, browserID, epoch)
		if err == nil && state == "absent" {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("view did not become absent: %s %v", state, err)
		case <-time.After(25 * time.Millisecond):
		}
	}
}

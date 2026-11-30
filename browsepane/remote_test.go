package browsepane

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getan/kitty-browse/internal/term"
	"github.com/getan/kitty-browse/internal/ui"
)

func TestSharedPaneForwardsTypingWithoutBrowserShortcuts(t *testing.T) {
	for _, r := range []rune{'q', 'r', 'T', 'W', '中'} {
		in, ok := remotePageKey(term.Event{Kind: term.KeyText, Rune: r})
		if !ok || in.Kind != "text" || in.Text != string(r) {
			t.Fatalf("page typing %q became a browser shortcut: %+v", r, in)
		}
	}
	if in, ok := remotePageKey(term.Event{Kind: term.KeyTab}); !ok || in.Key != "Tab" {
		t.Fatal("Tab cannot move between page fields")
	}
	if _, ok := remotePageKey(term.Event{Kind: term.KeyIgnored}); ok {
		t.Fatal("terminal metadata became page input")
	}
}

func TestSharedPaneIdleFooterNamesExternalOpen(t *testing.T) {
	for _, want := range []string{"Automation idle", "manual page input available", "Ctrl+O external"} {
		if !strings.Contains(sharedIdleFooter, want) {
			t.Fatalf("shared idle footer missing %q: %q", want, sharedIdleFooter)
		}
	}
	if strings.Contains(sharedIdleFooter, "Manual input ready") {
		t.Fatalf("shared idle footer still promises terminal input: %q", sharedIdleFooter)
	}
}

func TestRemotePaneOpensCurrentPageExternally(t *testing.T) {
	old := openExternalURL
	var got string
	openExternalURL = func(_ context.Context, raw string) error {
		got = raw
		return nil
	}
	t.Cleanup(func() { openExternalURL = old })

	p := &remotePane{model: ui.New("https://example.com/login")}
	if err := p.openExternal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got != "https://example.com/login" {
		t.Fatalf("opened %q, want current page URL", got)
	}
}

func TestRemotePaneExternalOpenFailureIsVisible(t *testing.T) {
	old := openExternalURL
	openExternalURL = func(context.Context, string) error { return errors.New("no opener") }
	t.Cleanup(func() { openExternalURL = old })

	p := &remotePane{model: ui.New("https://example.com/")}
	if err := p.openExternal(context.Background()); err == nil || !strings.Contains(err.Error(), "no opener") {
		t.Fatalf("external open failure = %v", err)
	}
}

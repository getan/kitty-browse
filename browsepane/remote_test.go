package browsepane

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getan/kitty-browse/browserhost"
	"github.com/getan/kitty-browse/internal/action"
	"github.com/getan/kitty-browse/internal/host"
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

func TestSharedPanePagePressTransfersFocusAndPinsGesture(t *testing.T) {
	ctx := context.Background()
	var got []browserhost.OperatorInput
	p := &remotePane{model: ui.New("about:blank"), info: action.Info{
		BrowserID: "view", ActiveTabID: "tab-a",
		Tabs: []action.TabInfo{{ID: "tab-a", TargetID: "target-a"}, {ID: "tab-b", TargetID: "target-b"}},
	}, sendInput: func(_ context.Context, in browserhost.OperatorInput) error {
		got = append(got, in)
		return nil
	}}
	p.shown = p.activeTarget()
	p.model.Handle(term.Event{Kind: term.KeyCtrlL})
	p.model.Interaction = host.InteractionState{Paused: true, InstanceEpoch: "view", PauseGeneration: 3, ContinuationVersion: 1}
	g := paneGeometry(32, 100, term.FallbackCellPixels(32, 100), 1000, 580)
	press := term.MouseEvent{Col: 8, Row: 5, Press: true}
	p.pageMouse(ctx, g, press)
	if len(got) != 1 || got[0].Kind != "pointer-down" || got[0].TargetID != "target-a" || got[0].X != 75 || got[0].Y != 50 || p.model.Editing {
		t.Fatalf("page press did not map or transfer focus: events=%+v editing=%v", got, p.model.Editing)
	}
	if _, handled := p.footerKey(term.Event{Kind: term.KeyTab}); handled || !p.model.Interaction.Paused {
		t.Fatal("page Tab was intercepted by recovery UI or changed pause")
	}
	if recovery, handled := p.footerKey(term.Event{Kind: term.KeyCtrlG}); !handled || recovery.Kind != ui.ActionResumeAutomation || recovery.PauseGeneration != 3 {
		t.Fatalf("explicit recovery shortcut lost: %+v", recovery)
	}
	p.info.ActiveTabID = "tab-b"
	press.Press = false
	p.pageMouse(ctx, g, press)
	press.Press = true
	p.pageMouse(ctx, g, press) // no frame drawn for B yet
	if len(got) != 2 || got[1].Kind != "pointer-cancel" || got[1].TargetID != "target-a" {
		t.Fatalf("stale gesture targeted the wrong frame: %+v", got)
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

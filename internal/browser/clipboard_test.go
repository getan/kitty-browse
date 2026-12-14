package browser

import (
	"strings"
	"testing"
)

// TestClipboardHookOverridesThePageAPIs: the hook has to replace the two calls a
// site's copy button can make, or the button keeps reaching the renderer that
// drops the text.
func TestClipboardHookOverridesThePageAPIs(t *testing.T) {
	for _, want := range []string{
		"navigator.clipboard.writeText =",
		"navigator.clipboard.write =",
		`document.execCommand = function(cmd)`,
		`String(cmd).toLowerCase() === "copy"`,
		clipboardBinding,
	} {
		if !strings.Contains(clipboardHook, want) {
			t.Errorf("the hook does not route %s", want)
		}
	}
}

// TestClipboardHookLeavesReadsAlone: a page must not gain the ability to read the
// clipboard, which the override could have granted by accident.
func TestClipboardHookLeavesReadsAlone(t *testing.T) {
	for _, forbidden := range []string{"clipboard.readText =", "clipboard.read ="} {
		if strings.Contains(clipboardHook, forbidden) {
			t.Errorf("the hook overrides %s, which grants a read", forbidden)
		}
	}
}

// TestClipboardHookIsIdempotent: injected into every document, it must not wrap
// itself twice or a copy would be sent twice.
func TestClipboardHookIsIdempotent(t *testing.T) {
	if !strings.Contains(clipboardHook, "__kittyBrowseClipboardHook") {
		t.Fatal("the hook carries no guard, so nested injection would double-send")
	}
}

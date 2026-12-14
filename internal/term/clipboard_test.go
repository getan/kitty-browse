package term

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

// TestClipboardWritesOSC52: a page copy leaves the pane as the one escape the
// terminal understands, with the text base64-encoded and nothing else around it.
func TestClipboardWritesOSC52(t *testing.T) {
	var out bytes.Buffer
	s := &Screen{out: &out}
	s.Clipboard("hello 世界")

	want := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("hello 世界")) + "\x07"
	if got := out.String(); got != want {
		t.Fatalf("clipboard escape = %q, want %q", got, want)
	}
}

// TestClipboardIgnoresEmptyText: a page that copies nothing must not emit an
// escape, which some terminals answer by clearing the clipboard the person
// already had.
func TestClipboardIgnoresEmptyText(t *testing.T) {
	var out bytes.Buffer
	s := &Screen{out: &out}
	s.Clipboard("")
	if out.Len() != 0 {
		t.Fatalf("empty copy wrote %q", out.String())
	}
}

// TestClipboardSurvivesNilScreen keeps the sink safe for a pane that never got
// a screen: a nil receiver is not a panic on a page copy.
func TestClipboardSurvivesNilScreen(t *testing.T) {
	var s *Screen
	s.Clipboard("text")
}

// TestClipboardPayloadRoundTrips pins the encoding a terminal decodes: the
// payload after "52;c;" and before BEL is base64 of the text, which is the only
// form a client accepts.
func TestClipboardPayloadRoundTrips(t *testing.T) {
	var out bytes.Buffer
	s := &Screen{out: &out}
	s.Clipboard("a\tb\nc")
	raw := out.String()
	payload := strings.TrimSuffix(strings.TrimPrefix(raw, "\x1b]52;c;"), "\x07")
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatalf("payload %q is not base64: %v", payload, err)
	}
	if string(decoded) != "a\tb\nc" {
		t.Fatalf("decoded = %q", decoded)
	}
}

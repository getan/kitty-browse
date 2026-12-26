package ui

import (
	"strings"
	"testing"

	"github.com/getan/kitty-browse/internal/host"
)

func TestInteractionFooter(t *testing.T) {
	for _, tc := range []struct {
		state host.InteractionState
		want  string
	}{
		{host.InteractionState{}, "Automation idle"},
		{host.InteractionState{Busy: true, Action: "click"}, "Agent operating: click"},
		{host.InteractionState{Busy: true, Action: "operator.input"}, "Manual input in progress"},
		{host.InteractionState{Busy: true, Action: "operator.input", Paused: true}, "Manual input in progress"},
		{host.InteractionState{Busy: true, Action: "snapshot", ReadOnly: true}, "Agent observing: snapshot"},
		{host.InteractionState{Completed: true, Action: "fill"}, "Agent finished: fill"},
		{host.InteractionState{Completed: true, Action: "operator.input"}, "Manual input finished"},
		{host.InteractionState{Paused: true, Reason: "captcha"}, "Automation paused: captcha"},
		{host.InteractionState{Busy: true, Action: "click", InputConflict: true}, "input ignored"},
		{host.InteractionState{Busy: true, Action: "click", Paused: true}, "please wait"},
	} {
		m := New("https://example.com")
		m.Interaction = tc.state
		if got := m.Footer(false); !strings.Contains(got, tc.want) {
			t.Fatalf("%+v: %q, want %q", tc.state, got, tc.want)
		}
	}
}

func TestIdleFooterDoesNotClaimManualInputReady(t *testing.T) {
	m := New("https://example.com")
	got := m.Footer(false)
	if strings.Contains(got, "Manual input ready") {
		t.Fatalf("idle footer still promises terminal input: %q", got)
	}
	if !strings.Contains(got, "Automation idle") || !strings.Contains(got, "manual page input available") {
		t.Fatalf("idle footer is not explicit: %q", got)
	}
}

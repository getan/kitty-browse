package browserhost

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestValidateOperatorInput(t *testing.T) {
	base := OperatorInput{BrowserID: "browser", TabID: "tab", TargetID: "target", Kind: "pointer-down", X: 10, Y: 20}
	for _, tc := range []struct {
		name  string
		event OperatorInput
		valid bool
	}{
		{"pointer", base, true},
		{"missing identity", OperatorInput{Kind: "pointer-down"}, false},
		{"nonfinite coordinate", func() OperatorInput { e := base; e.X = math.NaN(); return e }(), false},
		{"invalid scroll", func() OperatorInput { e := base; e.Kind = "scroll"; e.DeltaY = math.Inf(1); return e }(), false},
		{"text", func() OperatorInput { e := base; e.Kind = "text"; e.Text = "中文"; return e }(), true},
		{"oversized text", func() OperatorInput { e := base; e.Kind = "text"; e.Text = strings.Repeat("a", 4097); return e }(), false},
		{"editing key", func() OperatorInput { e := base; e.Kind = "key"; e.Key = "Backspace"; return e }(), true},
		{"unsupported key", func() OperatorInput { e := base; e.Kind = "key"; e.Key = "arbitrary"; return e }(), false},
		{"script refused", func() OperatorInput { e := base; e.Kind = "eval"; return e }(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateOperatorInput(tc.event); (err == nil) != tc.valid {
				t.Fatalf("validation error = %v, valid = %v", err, tc.valid)
			}
		})
	}
}

type cancelAwareOperatorSession struct {
	gotContext context.Context
	gotKind    string
	calls      int
}

func (s *cancelAwareOperatorSession) record(ctx context.Context, kind string) error {
	s.gotContext, s.gotKind = ctx, kind
	s.calls++
	return ctx.Err()
}

func (s *cancelAwareOperatorSession) MouseDownContext(ctx context.Context, _, _ float64) error {
	return s.record(ctx, "pointer-down")
}
func (s *cancelAwareOperatorSession) MouseHoverContext(ctx context.Context, _, _ float64) error {
	return s.record(ctx, "pointer-hover")
}
func (s *cancelAwareOperatorSession) MouseMoveContext(ctx context.Context, _, _ float64) error {
	return s.record(ctx, "pointer-move")
}
func (s *cancelAwareOperatorSession) MouseUpContext(ctx context.Context, _, _ float64) error {
	return s.record(ctx, "pointer-up")
}
func (s *cancelAwareOperatorSession) MouseCancelContext(ctx context.Context, _, _ float64) error {
	return s.record(ctx, "pointer-cancel")
}
func (s *cancelAwareOperatorSession) ScrollContext(ctx context.Context, _, _, _ float64) error {
	return s.record(ctx, "scroll")
}
func (s *cancelAwareOperatorSession) InsertTextContext(ctx context.Context, _ string) error {
	return s.record(ctx, "text")
}
func (s *cancelAwareOperatorSession) KeyPressContext(ctx context.Context, _ string) error {
	return s.record(ctx, "key")
}

func TestDispatchOperatorInputUsesCallerContextOnce(t *testing.T) {
	for _, kind := range []string{"pointer-down", "pointer-hover", "pointer-move", "pointer-up", "pointer-cancel", "scroll", "text", "key"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			sess := &cancelAwareOperatorSession{}
			err := dispatchOperatorInput(ctx, sess, OperatorInput{Kind: kind})
			if !errors.Is(err, context.Canceled) || sess.gotContext != ctx || sess.gotKind != kind || sess.calls != 1 {
				t.Fatalf("kind=%s error=%v gotKind=%s calls=%d", kind, err, sess.gotKind, sess.calls)
			}
		})
	}
}

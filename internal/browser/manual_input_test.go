package browser

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestInputOperationPropagatesCancellationWithoutClosingSession(t *testing.T) {
	session := &Session{ctx: context.Background()}
	caller, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- session.runInput(caller, time.Second, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("input operation did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("input error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("input did not stop when its caller was canceled")
	}
	if err := session.ctx.Err(); err != nil {
		t.Fatalf("canceling input canceled the session: %v", err)
	}
}

func TestCanceledInputIsNotDispatched(t *testing.T) {
	session := &Session{ctx: context.Background()}
	caller, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := session.runInput(caller, time.Second, func(context.Context) error {
		calls++
		return nil
	})
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("input error = %v, calls = %d; want canceled without dispatch", err, calls)
	}
}

func TestInputOperationStopsWhenSessionCloses(t *testing.T) {
	lifetime, closeSession := context.WithCancel(context.Background())
	session := &Session{ctx: lifetime}
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- session.runInput(context.Background(), time.Second, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		closeSession()
		t.Fatal("input operation did not start")
	}
	closeSession()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("input error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("input did not stop when the session closed")
	}
}

func TestInputOperationHasBoundedDuration(t *testing.T) {
	session := &Session{ctx: context.Background()}
	err := session.runInput(context.Background(), 10*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("input error = %v, want deadline exceeded", err)
	}
}

func TestManualInputMethodsHonorCanceledCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &Session{ctx: context.Background()}
	for name, call := range map[string]func() error{
		"down":   func() error { return s.MouseDownContext(ctx, 1, 2) },
		"hover":  func() error { return s.MouseHoverContext(ctx, 1, 2) },
		"move":   func() error { return s.MouseMoveContext(ctx, 1, 2) },
		"up":     func() error { return s.MouseUpContext(ctx, 1, 2) },
		"cancel": func() error { return s.MouseCancelContext(ctx, 1, 2) },
		"text":   func() error { return s.InsertTextContext(ctx, "x") },
		"key":    func() error { return s.KeyPressContext(ctx, "Enter") },
	} {
		t.Run(name, func(t *testing.T) {
			if err := call(); !errors.Is(err, context.Canceled) {
				t.Fatalf("input error = %v, want context.Canceled", err)
			}
		})
	}
}

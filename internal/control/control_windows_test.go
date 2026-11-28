//go:build windows

package control

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestNamedPipeCaptureRoundTrip(t *testing.T) {
	endpoint := fmt.Sprintf(`\\.\pipe\golder-control-%d-%d`, os.Getpid(), time.Now().UnixNano())
	server, err := Start(endpoint, func(_ context.Context, fullPage bool) ([]byte, error) {
		if fullPage {
			return []byte("full-png"), nil
		}
		return []byte("viewport-png"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })

	got, err := Capture(context.Background(), endpoint, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "viewport-png" {
		t.Fatalf("capture = %q, want viewport-png", got)
	}
}

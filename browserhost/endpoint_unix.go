//go:build unix

package browserhost

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var (
	errEndpointLive      = errors.New("endpoint is live")
	errEndpointNotSocket = errors.New("endpoint is not a socket")
)

// SharedSocket returns the hub endpoint. Unix keeps the historical short path.
func SharedSocket(dir string) string { return filepath.Join(dir, "hub.sock") }

// ViewSocket returns one conversation's control endpoint.
func ViewSocket(dir, id string) string { return filepath.Join(dir, id+".sock") }

// ensureEndpointAvailable removes a stale Unix socket and rejects a live one.
func ensureEndpointAvailable(_ context.Context, endpoint string) error {
	info, err := os.Lstat(endpoint)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return errEndpointNotSocket
	}
	conn, dialErr := net.DialTimeout("unix", endpoint, time.Second)
	if dialErr == nil {
		_ = conn.Close()
		return errEndpointLive
	}
	if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, os.ErrNotExist) {
		return dialErr
	}
	return os.Remove(endpoint)
}

// prepareReplace is a no-op on Unix: os.Rename atomically replaces the target.
func prepareReplace(string) error { return nil }

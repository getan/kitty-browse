//go:build windows

package browserhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/getan/kitty-browse/internal/transport"
)

var (
	errEndpointLive      = errors.New("endpoint is live")
	errEndpointNotSocket = errors.New("endpoint is not a socket")
)

// SharedSocket returns the hub named pipe. The hash keeps different projects
// and runtime directories apart without exposing the path in the pipe name.
func SharedSocket(dir string) string { return pipeName("hub", dir) }

// ViewSocket returns one conversation's control named pipe.
func ViewSocket(dir, id string) string { return pipeName("view", filepath.Join(dir, id)) }

func pipeName(kind, value string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(value))))
	return `\\.\pipe\golder-` + kind + `-` + hex.EncodeToString(sum[:12])
}

// ensureEndpointAvailable proves that a pipe is not already serving. Named
// pipes have no filesystem entry to remove.
func ensureEndpointAvailable(ctx context.Context, endpoint string) error {
	conn, err := transport.Dial(ctx, endpoint)
	if err == nil {
		_ = conn.Close()
		return errEndpointLive
	}
	if transport.IsNotRunning(err) {
		return nil
	}
	return err
}

// prepareReplace removes the previous token file; Windows os.Rename does not
// replace an existing destination.
func prepareReplace(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

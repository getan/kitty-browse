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

	"github.com/getan/kitty-browse/internal/transport"
)

// WithStoppedSharedHub serializes a bounded metadata-only operation against a
// hub starting for this profile. It does not kill processes or prove Chromium
// exited. Any untrusted, live or ambiguous endpoint prevents the callback.
func WithStoppedSharedHub(ctx context.Context, opts SharedOptions, viewID string, fn func() error) error {
	if ctx == nil || fn == nil || !filepath.IsAbs(opts.RuntimeDir) || !validViewID(viewID) {
		return errors.New("invalid stopped-hub inspection")
	}
	for path := filepath.Clean(opts.RuntimeDir); path != filepath.Dir(path); path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("browser hub directory is unavailable or traverses a symlink")
		}
	}
	info, err := os.Lstat(opts.RuntimeDir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !transport.Owned(opts.RuntimeDir) {
		return errors.New("browser hub directory is not private and owned")
	}
	unlock, err := transport.Lock(filepath.Join(opts.RuntimeDir, "hub.lock"))
	if err != nil {
		return errors.New("browser hub is running or its lock is unavailable")
	}
	defer unlock()
	for _, endpoint := range []string{SharedSocket(opts.RuntimeDir), ViewSocket(opts.RuntimeDir, viewID)} {
		dead, err := stoppedEndpoint(ctx, endpoint)
		if err != nil || !dead {
			return errors.New("browser endpoint may still be live")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

func stoppedEndpoint(ctx context.Context, endpoint string) (bool, error) {
	before, err := os.Lstat(endpoint)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil || before.Mode()&os.ModeSocket == 0 || before.Mode().Perm()&0o077 != 0 || !transport.Owned(endpoint) {
		return false, errors.New("browser endpoint is not a trusted socket")
	}
	probe, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(probe, "unix", endpoint)
	if err == nil {
		_ = conn.Close()
		return false, nil
	}
	if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, syscall.ENOENT) {
		return false, err
	}
	after, statErr := os.Lstat(endpoint)
	if errors.Is(statErr, os.ErrNotExist) {
		return true, nil
	}
	return statErr == nil && os.SameFile(before, after), statErr
}

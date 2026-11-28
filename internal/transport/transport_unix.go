//go:build unix

package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Listen creates an owner-only Unix-domain socket. The returned cleanup removes
// the socket only when it is still the same filesystem entry created here.
func Listen(endpoint string) (net.Listener, func() error, error) {
	if endpoint == "" {
		return nil, nil, errors.New("control socket path is empty")
	}
	if err := ensureParent(endpoint); err != nil {
		return nil, nil, err
	}
	if _, err := os.Lstat(endpoint); err == nil {
		return nil, nil, fmt.Errorf("control socket path already exists: %s", endpoint)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("inspect control socket path: %w", err)
	}

	addr := &net.UnixAddr{Name: endpoint, Net: "unix"}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen on control socket: %w", err)
	}
	listener.SetUnlinkOnClose(false)
	info, err := os.Lstat(endpoint)
	if err != nil {
		_ = listener.Close()
		return nil, nil, fmt.Errorf("inspect new control socket: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = listener.Close()
			current, statErr := os.Lstat(endpoint)
			if statErr == nil && os.SameFile(info, current) {
				_ = os.Remove(endpoint)
			}
		}
	}()
	if err := os.Chmod(endpoint, 0o600); err != nil {
		return nil, nil, fmt.Errorf("secure control socket: %w", err)
	}
	current, err := os.Lstat(endpoint)
	if err != nil {
		return nil, nil, fmt.Errorf("verify new control socket: %w", err)
	}
	if !os.SameFile(info, current) {
		return nil, nil, errors.New("control socket path changed during startup")
	}
	ok = true
	return listener, func() error {
		current, err := os.Lstat(endpoint)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if os.SameFile(info, current) {
			return os.Remove(endpoint)
		}
		return nil
	}, nil
}

func ensureParent(socketPath string) error {
	parent := filepath.Dir(socketPath)
	if info, err := os.Stat(parent); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("control socket parent is not a directory: %s", parent)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect control socket parent: %w", err)
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("create control socket parent: %w", err)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		return fmt.Errorf("secure control socket parent: %w", err)
	}
	return nil
}

// Dial connects to the local control endpoint.
func Dial(ctx context.Context, endpoint string) (net.Conn, error) {
	if endpoint == "" {
		return nil, errors.New("control socket path is empty")
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	return dialer.DialContext(ctx, "unix", endpoint)
}

// Validate proves that endpoint is an owner-only Unix socket in a directory
// other users cannot replace.
func Validate(endpoint string) error {
	if endpoint == "" {
		return errors.New("control socket path is empty")
	}
	info, err := os.Stat(endpoint)
	if err != nil {
		return fmt.Errorf("control socket %s: %w", endpoint, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s is not a Unix socket", endpoint)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("control socket %s is accessible by other users (%04o); it must be owner-only", endpoint, perm)
	}
	dir := filepath.Dir(endpoint)
	if di, err := os.Stat(dir); err == nil {
		if di.Mode().Perm()&0o002 != 0 && di.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("control socket directory %s is world-writable", dir)
		}
	}
	return nil
}

// ValidateFile checks an owner-only regular file such as the shared hub token.
func ValidateFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s is accessible by other users (%04o)", path, perm)
	}
	if !Owned(path) {
		return fmt.Errorf("%s is not owned by the current user", path)
	}
	return nil
}

// Owned reports whether path is owned by the current user.
func Owned(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid())
}

// Lock takes a non-blocking exclusive lock on path.
func Lock(path string) (func(), error) {
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !Owned(path) {
		_ = f.Close()
		return nil, errors.New("untrusted hub lock")
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(fd, syscall.LOCK_UN); _ = f.Close() }, nil
}

// IsNotRunning reports whether err means no live endpoint existed.
func IsNotRunning(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) || errors.Is(err, os.ErrNotExist)
}

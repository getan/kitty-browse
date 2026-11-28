//go:build windows

package browser

import (
	"os"

	"golang.org/x/sys/windows"
)

// acquireProfileLock takes a non-blocking exclusive lock on the profile lock
// file. The handle stays open until releaseProfileLock, so a second process
// (or a second browser in this process) cannot open the same profile.
func acquireProfileLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	overlapped := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, overlapped); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func releaseProfileLock(f *os.File) error {
	if f == nil {
		return nil
	}
	overlapped := new(windows.Overlapped)
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, overlapped)
	return f.Close()
}

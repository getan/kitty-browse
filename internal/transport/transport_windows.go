//go:build windows

package transport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const pipePrefix = `\\.\pipe\`

// Listen creates a current-user-only named pipe.
func Listen(endpoint string) (net.Listener, func() error, error) {
	if err := Validate(endpoint); err != nil {
		return nil, nil, err
	}
	config := &winio.PipeConfig{}
	if descriptor := currentUserDescriptor(); descriptor != "" {
		config.SecurityDescriptor = descriptor
	}
	listener, err := winio.ListenPipe(endpoint, config)
	if err != nil {
		return nil, nil, fmt.Errorf("listen on control pipe: %w", err)
	}
	return listener, func() error { return nil }, nil
}

// Dial connects to a named pipe.
func Dial(ctx context.Context, endpoint string) (net.Conn, error) {
	if err := Validate(endpoint); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := 3 * time.Second
	conn, err := winio.DialPipe(endpoint, &timeout)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// Validate checks the opaque endpoint shape without touching the filesystem.
func Validate(endpoint string) error {
	if endpoint == "" {
		return errors.New("control pipe name is empty")
	}
	if !strings.HasPrefix(strings.ToLower(endpoint), pipePrefix) {
		return fmt.Errorf("%s is not a Windows named pipe", endpoint)
	}
	name := endpoint[len(pipePrefix):]
	if name == "" || strings.ContainsAny(name, "\r\n") {
		return fmt.Errorf("invalid Windows named pipe %q", endpoint)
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
	if !Owned(path) {
		return fmt.Errorf("%s is not owned by the current user", path)
	}
	return nil
}

// Owned reports whether path is owned by the current user. An elevated process
// creates objects owned by BUILTIN\Administrators by default, so that owner is
// accepted only while the current token is actually a member of the group.
func Owned(path string) bool {
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := descriptor.Owner()
	if err != nil || owner == nil {
		return false
	}
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		return false
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil || user.User.Sid == nil {
		return false
	}
	if owner.Equals(user.User.Sid) {
		return true
	}
	if defaultOwner, err := tokenDefaultOwner(token); err == nil && defaultOwner != nil && owner.Equals(defaultOwner) {
		return true
	}
	administrators, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil || !owner.Equals(administrators) {
		return false
	}
	member, err := token.IsMember(administrators)
	return err == nil && member
}

type tokenOwner struct {
	Owner *windows.SID
}

// tokenDefaultOwner returns a copy of the owner SID Windows assigns to new
// objects from this token. An elevated token normally assigns
// BUILTIN\Administrators even when the process runs under a user account.
func tokenDefaultOwner(token windows.Token) (*windows.SID, error) {
	var size uint32
	err := windows.GetTokenInformation(token, windows.TokenOwner, nil, 0, &size)
	if err != nil && !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return nil, err
	}
	if size == 0 {
		return nil, errors.New("token owner is empty")
	}
	buffer := make([]byte, size)
	if err := windows.GetTokenInformation(token, windows.TokenOwner, &buffer[0], size, &size); err != nil {
		return nil, err
	}
	owner := (*tokenOwner)(unsafe.Pointer(&buffer[0])).Owner
	if owner == nil {
		return nil, errors.New("token owner is nil")
	}
	length := int(windows.GetLengthSid(owner))
	if length <= 0 {
		return nil, errors.New("token owner SID is invalid")
	}
	clone := make([]byte, length)
	copy(clone, unsafe.Slice((*byte)(unsafe.Pointer(owner)), length))
	return (*windows.SID)(unsafe.Pointer(&clone[0])), nil
}

// Lock takes a non-blocking named-mutex lock for path.
func Lock(path string) (func(), error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(strings.ToLower(abs)))
	name := `Local\golder-browser-` + hex.EncodeToString(sum[:8])
	handle, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(name))
	if err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			_ = windows.CloseHandle(handle)
			return nil, fmt.Errorf("lock %s is already held", path)
		}
		if handle != 0 {
			_ = windows.CloseHandle(handle)
		}
		return nil, err
	}
	return func() {
		_ = windows.ReleaseMutex(handle)
		_ = windows.CloseHandle(handle)
	}, nil
}

// IsNotRunning reports whether err means no live pipe existed.
func IsNotRunning(err error) bool {
	return errors.Is(err, windows.ERROR_FILE_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_PIPE_BUSY) ||
		errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(err, windows.ERROR_NO_DATA) ||
		errors.Is(err, os.ErrNotExist)
}

func currentUserDescriptor() string {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		return ""
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil || user.User.Sid == nil {
		return ""
	}
	return fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;%s)", user.User.Sid.String())
}

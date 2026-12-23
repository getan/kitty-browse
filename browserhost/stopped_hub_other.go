//go:build !unix

package browserhost

import (
	"context"
	"errors"
)

// WithStoppedSharedHub fails closed where a stopped owner cannot be verified.
func WithStoppedSharedHub(context.Context, SharedOptions, string, func() error) error {
	return errors.New("stopped browser hub inspection is unavailable on this platform")
}

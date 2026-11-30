package browsepane

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"runtime"
)

// openExternalURL hands one already-validated http(s) URL to the desktop's
// default browser. It is a package seam so tests can assert the selected URL
// without launching a browser.
var openExternalURL = openExternalURLWithOS

func validateExternalURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("only http(s) URLs can be opened externally")
	}
	if parsed.Host == "" || parsed.User != nil {
		return nil, errors.New("external URL must have a host and no credentials")
	}
	return parsed, nil
}

func openExternalURLWithOS(ctx context.Context, raw string) error {
	parsed, err := validateExternalURL(raw)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name, args = "open", []string{parsed.String()}
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", parsed.String()}
	case "linux", "freebsd", "openbsd", "netbsd":
		name, args = "xdg-open", []string{parsed.String()}
	default:
		return fmt.Errorf("external open is unsupported on %s", runtime.GOOS)
	}
	if err := exec.CommandContext(ctx, name, args...).Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

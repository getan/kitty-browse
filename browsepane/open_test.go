package browsepane

import (
	"context"
	"testing"
)

func TestValidateExternalURL(t *testing.T) {
	for _, raw := range []string{
		"http://example.com/",
		"https://example.com/login?next=/app",
	} {
		if _, err := validateExternalURL(raw); err != nil {
			t.Errorf("validateExternalURL(%q) = %v", raw, err)
		}
	}
	for _, raw := range []string{
		"",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"https://user:pass@example.com/",
		"https:///missing-host",
	} {
		if _, err := validateExternalURL(raw); err == nil {
			t.Errorf("validateExternalURL(%q) accepted an unsafe URL", raw)
		}
	}
}

func TestOpenExternalRejectsUnsafeURLBeforeSpawning(t *testing.T) {
	for _, raw := range []string{"file:///etc/passwd", "javascript:alert(1)", "https://user:pass@example.com/"} {
		if err := openExternalURLWithOS(context.Background(), raw); err == nil {
			t.Errorf("openExternalURLWithOS(%q) accepted an unsafe URL", raw)
		}
	}
}

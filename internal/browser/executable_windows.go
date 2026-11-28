//go:build windows

package browser

import (
	"os"
	"path/filepath"
)

// defaultExecutablePath prefers Chrome and falls back to Chromium-based Edge.
// An explicit KITTY_BROWSE_CHROME or Options.Chrome always wins upstream.
func defaultExecutablePath() string {
	roots := []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LocalAppData")}
	for _, root := range roots {
		if root == "" {
			continue
		}
		path := filepath.Join(root, `Google\Chrome\Application\chrome.exe`)
		if regularFile(path) {
			return path
		}
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		path := filepath.Join(root, `Microsoft\Edge\Application\msedge.exe`)
		if regularFile(path) {
			return path
		}
	}
	return ""
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

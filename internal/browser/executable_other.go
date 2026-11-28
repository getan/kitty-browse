//go:build !windows

package browser

// defaultExecutablePath leaves browser discovery to chromedp on macOS/Linux.
func defaultExecutablePath() string { return "" }

package browser

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/chromedp/chromedp"
)

const (
	profileStateFile = "kitty-browse-state.json"
	profileLockFile  = ".kitty-browse.lock"
	maxUserAgentLen  = 4096

	privateProfilePrefix = "kitty-browse-private-"
	privateOwnerFile     = "owner.pid"
	privateProfileMaxAge = time.Hour

	// MacAppCodeSignClone makes Chromium clone the whole app bundle into
	// /private/var/folders/.../X on macOS. Automation launchers hit a Chromium
	// bug where those clones survive the browser (crbug.com/379125944), so keep
	// the default feature list and disable that one feature.
	chromiumDisabledFeatures = "Translate,BlinkGenPropertyTrees,MacAppCodeSignClone"
)

type chromiumLaunchFlag struct {
	name  string
	value any
}

// Chrome's component updater can put multi-gigabyte speech and on-device
// optimization models in an otherwise tiny automation profile. Browser binary
// updates are the host package manager's job; kitty-browse needs none of these
// background components, so prevent them at the process boundary.
var profileHygieneFlags = []chromiumLaunchFlag{
	{name: "disable-component-update", value: true},
}

// LaunchOptions controls the Chromium process created from the returned
// allocator context. Stealth is on by default in kitty-browse, so the process UA
// is the browser's real one with only the headless token removed. An empty
// UserAgent lets that normalization happen; a non-empty one takes precedence.
type LaunchOptions struct {
	ExecutablePath string
	ProfileDir     string
	DownloadDir    string
	// ProxyServer is an explicit Chromium proxy. Ambient HTTP_PROXY variables
	// are deliberately not read; callers must opt in with a reviewed value.
	ProxyServer string
	UserAgent   string
	Private     bool
	Stealth     bool
	// BrowserOutput receives Chromium's diagnostic output only when explicitly
	// provided. Private mode ignores it, just like kitty-browse's debug log.
	BrowserOutput  io.Writer
	RequireSandbox bool
}

// ProfileInfo describes the kitty-browse-owned data associated with a browser
// context. Private contexts do not have persistent profile or state paths.
type ProfileInfo struct {
	Dir         string
	DownloadDir string
	Private     bool
	StatePath   string
}

// DefaultProfileDir returns kitty-browse's default, independent Chromium
// profile. It never points at or copies a user's regular Chrome profile.
func DefaultProfileDir() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		var err error
		base, err = os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("find user config directory: %w", err)
		}
	}
	if base == "" {
		return "", fmt.Errorf("user config directory is empty")
	}
	abs, err := filepath.Abs(filepath.Join(base, "kitty-browse", "profiles", "default"))
	if err != nil {
		return "", fmt.Errorf("resolve default profile directory: %w", err)
	}
	return abs, nil
}

// NewBrowserContext creates a chromedp exec-allocator context. Persistent
// contexts use a kitty-browse profile protected by a non-blocking process lock;
// private contexts leave user-data-dir unset so chromedp creates and removes a
// temporary directory when Chromium actually starts.
func NewBrowserContext(parent context.Context, opts LaunchOptions) (context.Context, context.CancelFunc, ProfileInfo, error) {
	var empty ProfileInfo
	if opts.Private && opts.ProfileDir != "" {
		return nil, nil, empty, fmt.Errorf("private browsing cannot use a persistent profile directory")
	}
	if err := validateUserAgent(opts.UserAgent); err != nil {
		return nil, nil, empty, err
	}
	proxyServer, err := normalizeProxyServer(opts.ProxyServer)
	if err != nil {
		return nil, nil, empty, err
	}

	// Clone the defaults rather than appending to their backing array. This
	// prevents one launch's options from mutating chromedp's package defaults or
	// leaking into a later launch.
	allocatorOptions := make([]chromedp.ExecAllocatorOption, len(chromedp.DefaultExecAllocatorOptions))
	copy(allocatorOptions, chromedp.DefaultExecAllocatorOptions[:])
	allocatorOptions = append(
		allocatorOptions,
		chromedp.Flag("disable-features", chromiumDisabledFeatures),
	)
	for _, flag := range profileHygieneFlags {
		allocatorOptions = append(allocatorOptions, chromedp.Flag(flag.name, flag.value))
	}
	if opts.RequireSandbox {
		allocatorOptions = append(allocatorOptions, chromedp.Flag("no-sandbox", false))
	}
	if opts.BrowserOutput != nil && !opts.Private {
		allocatorOptions = append(allocatorOptions, chromedp.CombinedOutput(opts.BrowserOutput))
	}
	executable := opts.ExecutablePath
	if executable == "" {
		executable = defaultExecutablePath()
	}
	if executable != "" {
		allocatorOptions = append(allocatorOptions, chromedp.ExecPath(executable))
	}
	if proxyServer != "" {
		allocatorOptions = append(allocatorOptions, chromedp.ProxyServer(proxyServer))
	}
	if opts.Stealth {
		allocatorOptions = append(allocatorOptions,
			chromedp.Flag("enable-automation", false),
			chromedp.Flag("disable-blink-features", "AutomationControlled"),
		)
	}
	// Per-target CDP overrides keep HTTP and navigator UA aligned. Do not set
	// the process UA flag: Browser.getVersion must retain the native identity.
	identity := IdentityOptions{Stealth: opts.Stealth, UserAgent: opts.UserAgent}

	if opts.Private {
		privateDir, err := preparePrivateProfile()
		if err != nil {
			return nil, nil, empty, err
		}
		allocatorOptions = append(allocatorOptions, chromedp.UserDataDir(privateDir))
		// Keep implicit downloads inside the owner-marked profile. A crash then
		// leaves one classifiable tree for the stale-profile collector instead of
		// an unowned downloads directory that can grow forever.
		downloadDir, _, err := prepareDownloadDir(opts.DownloadDir, privateDir)
		if err != nil {
			_ = os.RemoveAll(privateDir)
			return nil, nil, empty, err
		}
		ctx, allocatorCancel := chromedp.NewExecAllocator(parent, allocatorOptions...)
		var once sync.Once
		cancel := func() {
			once.Do(func() {
				allocatorCancel()
				_ = os.RemoveAll(privateDir)
			})
		}
		ctx = withIdentityOptions(ctx, identity)
		ctx = withDownloadConfig(ctx, newDownloadConfig(downloadDir))
		return ctx, cancel, ProfileInfo{DownloadDir: downloadDir, Private: true}, nil
	}

	profileDir, err := resolveProfileDir(opts.ProfileDir)
	if err != nil {
		return nil, nil, empty, err
	}
	if err := prepareProfileDir(profileDir); err != nil {
		return nil, nil, empty, err
	}
	lock, err := acquireProfileLock(filepath.Join(profileDir, profileLockFile))
	if err != nil {
		return nil, nil, empty, fmt.Errorf("lock profile %q: %w", profileDir, err)
	}
	releaseOnError := func(err error) (context.Context, context.CancelFunc, ProfileInfo, error) {
		_ = releaseProfileLock(lock)
		return nil, nil, empty, err
	}
	// A profile is persistent so cookies and logins survive, not so the last
	// window's tabs come back: the browser shows what this process opened. Left
	// alone, a profile from a process that was killed restores its old tabs and
	// activates one of them, pushing the requested page into the background.
	if err := discardRestoredSession(profileDir); err != nil {
		return releaseOnError(err)
	}
	if err := pruneRegenerableProfileCaches(profileDir); err != nil {
		return releaseOnError(err)
	}
	downloadDir, _, err := prepareDownloadDir(opts.DownloadDir, profileDir)
	if err != nil {
		return releaseOnError(err)
	}

	allocatorOptions = append(allocatorOptions, chromedp.UserDataDir(profileDir))
	ctx, allocatorCancel := chromedp.NewExecAllocator(parent, allocatorOptions...)
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			// NewExecAllocator's cancel waits for all allocated browsers. Keep the
			// advisory lock until that wait has completed.
			allocatorCancel()
			_ = releaseProfileLock(lock)
		})
	}
	info := ProfileInfo{
		Dir:         profileDir,
		DownloadDir: downloadDir,
		StatePath:   filepath.Join(profileDir, profileStateFile),
	}
	ctx = withIdentityOptions(ctx, identity)
	ctx = withDownloadConfig(ctx, newDownloadConfig(downloadDir))
	return ctx, cancel, info, nil
}

// pruneRegenerableProfileCaches removes only browser-generated caches and
// downloaded optional components. Cookies, Local Storage, IndexedDB, history,
// downloads and every other login-bearing file remain untouched.
func pruneRegenerableProfileCaches(profileDir string) error {
	paths := []string{
		"component_crx_cache",
		"SODALanguagePacks",
		"OptGuideOnDeviceModel",
		"optimization_guide_model_store",
		"ShaderCache",
		"GrShaderCache",
		"GraphiteDawnCache",
		"DawnGraphiteCache",
		"DawnWebGPUCache",
		filepath.Join("Default", "Cache"),
		filepath.Join("Default", "Code Cache"),
		filepath.Join("Default", "GPUCache"),
		filepath.Join("Default", "DawnGraphiteCache"),
		filepath.Join("Default", "DawnWebGPUCache"),
	}
	for _, relative := range paths {
		path := filepath.Join(profileDir, relative)
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("prune regenerable browser cache %q: %w", path, err)
		}
	}
	return nil
}

// normalizeProxyServer validates the explicit command-line proxy before any
// profile is touched. Chromium accepts HTTP(S) and SOCKS5 proxy servers; curl's
// socks5h spelling has the same remote-DNS semantics in Chromium and is
// normalized to socks5. Credentials stay out of argv and process listings.
func normalizeProxyServer(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("proxy server must use http://, https://, socks5:// or socks5h:// with a host")
	}
	if u.User != nil {
		return "", fmt.Errorf("proxy server credentials are not accepted in browser argv")
	}
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("proxy server URL must not contain a path")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5":
		u.Scheme = strings.ToLower(u.Scheme)
	case "socks5h":
		u.Scheme = "socks5"
	default:
		return "", fmt.Errorf("proxy server must use http://, https://, socks5:// or socks5h:// with a host")
	}
	u.Path, u.RawPath = "", ""
	return u.String(), nil
}

// prepareDownloadDir creates an owner-only download directory. Private
// contexts use a temporary directory unless the caller explicitly chooses an
// artifact directory; persistent contexts default to <profile>/Downloads.
func prepareDownloadDir(configured, profileDir string) (dir string, temporary bool, err error) {
	if strings.TrimSpace(configured) == "" {
		if profileDir == "" {
			dir, err = os.MkdirTemp("", "kitty-browse-downloads-")
			if err != nil {
				return "", false, fmt.Errorf("create private download directory: %w", err)
			}
			temporary = true
		} else {
			dir = filepath.Join(profileDir, "Downloads")
		}
	} else {
		dir, err = filepath.Abs(configured)
		if err != nil {
			return "", false, fmt.Errorf("resolve download directory %q: %w", configured, err)
		}
		dir = filepath.Clean(dir)
	}
	if info, statErr := os.Lstat(dir); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("download path %q is a symbolic link", dir)
		}
		if !info.IsDir() {
			return "", false, fmt.Errorf("download path %q is not a directory", dir)
		}
	} else if !os.IsNotExist(statErr) {
		return "", false, fmt.Errorf("inspect download directory %q: %w", dir, statErr)
	} else if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, fmt.Errorf("create download directory %q: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		if temporary {
			_ = os.RemoveAll(dir)
		}
		return "", false, fmt.Errorf("secure download directory %q: %w", dir, err)
	}
	return dir, temporary, nil
}

func preparePrivateProfile() (string, error) {
	dir, err := os.MkdirTemp("", privateProfilePrefix)
	if err != nil {
		return "", fmt.Errorf("create private profile directory: %w", err)
	}
	owner := filepath.Join(dir, privateOwnerFile)
	if err := os.WriteFile(owner, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("write private profile owner: %w", err)
	}
	return dir, nil
}

// PruneStalePrivateProfiles removes private Chromium profiles left behind when
// a previous kitty-browse process was killed before it could cancel its
// allocator. A profile is kept while the recorded owner PID is alive.
func PruneStalePrivateProfiles(now time.Time) {
	root := os.TempDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), privateProfilePrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < privateProfileMaxAge {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if pid, ok := readPrivateOwner(path); ok && processAlive(pid) {
			continue
		}
		_ = os.RemoveAll(path)
	}
}

func readPrivateOwner(dir string) (int, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, privateOwnerFile))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func validateUserAgent(userAgent string) error {
	if len(userAgent) > maxUserAgentLen {
		return fmt.Errorf("user agent is too long (maximum %d bytes)", maxUserAgentLen)
	}
	if !utf8.ValidString(userAgent) {
		return fmt.Errorf("user agent is not valid UTF-8")
	}
	for _, r := range userAgent {
		if unicode.IsControl(r) {
			return fmt.Errorf("user agent contains a control character")
		}
	}
	return nil
}

func resolveProfileDir(configured string) (string, error) {
	if configured == "" {
		return DefaultProfileDir()
	}
	abs, err := filepath.Abs(configured)
	if err != nil {
		return "", fmt.Errorf("resolve profile directory %q: %w", configured, err)
	}
	return filepath.Clean(abs), nil
}

func prepareProfileDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("profile directory is empty")
	}
	info, err := os.Stat(dir)
	switch {
	case err == nil && !info.IsDir():
		return fmt.Errorf("profile path %q is not a directory", dir)
	case err != nil && !os.IsNotExist(err):
		return fmt.Errorf("inspect profile directory %q: %w", dir, err)
	case os.IsNotExist(err):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create profile directory %q: %w", dir, err)
		}
	}
	// Only secure the profile itself; do not change permissions on any existing
	// parent selected by the user.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("secure profile directory %q: %w", dir, err)
	}
	return nil
}

// discardRestoredSession removes the files Chromium uses to reopen a previous
// window. It touches nothing else in the profile: cookies, storage and history
// stay.
func discardRestoredSession(profileDir string) error {
	profile := filepath.Join(profileDir, "Default")
	targets := []string{
		filepath.Join(profile, "Sessions"),
		filepath.Join(profile, "Current Session"),
		filepath.Join(profile, "Current Tabs"),
		filepath.Join(profile, "Last Session"),
		filepath.Join(profile, "Last Tabs"),
	}
	for _, path := range targets {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("discard restored session %q: %w", path, err)
		}
	}
	return nil
}

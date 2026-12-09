// Package updater replaces the running CLI with a newer release.
//
// A Channel says where releases come from: GitHub releases (the default, webda.cli's own) or a pointer channel,
// for an application that embeds this CLI and publishes its own binaries (a URL returning the latest version,
// and URL templates for the binary and its checksum). Every install is verified against a published SHA-256
// before the executable is replaced.
package updater

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	semver "github.com/Masterminds/semver/v3"
)

const (
	defaultGitHubRepo = "loopingz/webda.cli"
	defaultPrefix     = "webda-cli"
	// checksumsAsset is the sha256sum listing attached to each GitHub release.
	checksumsAsset = "checksums.txt"
)

// Indirections that tests replace to reach failures the system does not produce on demand.
var (
	osExecutable = os.Executable
	evalSymlinks = filepath.EvalSymlinks
	chmod        = os.Chmod
)

// NeedsUpdate returns true if currentVersion does not satisfy the constraint.
// Returns false for dev builds or empty constraints.
func NeedsUpdate(currentVersion, constraint string) (bool, error) {
	if currentVersion == "dev" || constraint == "" {
		return false, nil
	}
	v, err := semver.NewVersion(currentVersion)
	if err != nil {
		return false, nil // unparseable version, skip check
	}
	c, err := semver.NewConstraint(constraint)
	if err != nil {
		return false, fmt.Errorf("invalid version constraint %q: %w", constraint, err)
	}
	return !c.Check(v), nil
}

// AssetName returns the expected release asset filename for the given OS and architecture.
func AssetName(goos, goarch string) string {
	return assetName(defaultPrefix, goos, goarch)
}

func assetName(prefix, goos, goarch string) string {
	name := fmt.Sprintf("%s-%s-%s", prefix, goos, goarch)
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// Channel is where releases come from.
//
// With LatestURL empty it is a GitHub channel: the latest release of webda.cli on GitHub, or ReleasesURL when set
// (a base whose /latest answers like the GitHub release API, such as the server's cli.download_url). Its binaries
// are verified against the release's checksums.txt.
//
// With LatestURL set it is a pointer channel: LatestURL answers the latest version as plain text, and AssetURL
// and ChecksumURL are templates where {version} and {asset} are replaced. ChecksumURL defaults to AssetURL
// followed by ".sha256"; the checksum file holds either a bare hex digest or sha256sum lines.
type Channel struct {
	// Prefix names the binaries: <Prefix>-<os>-<arch>, plus .exe on Windows. Default "webda-cli".
	Prefix      string
	ReleasesURL string
	LatestURL   string
	AssetURL    string
	ChecksumURL string
	// Client defaults to an http.Client with a 5 minute timeout.
	Client *http.Client
}

// Release is a version of the channel and where its binary for this platform is.
type Release struct {
	Version     string `json:"version"`
	AssetURL    string `json:"asset_url"`
	ChecksumURL string `json:"checksum_url"`
}

func (c Channel) prefix() string {
	if c.Prefix == "" {
		return defaultPrefix
	}
	return c.Prefix
}

func (c Channel) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

// key identifies the channel in the check cache.
func (c Channel) key() string {
	return strings.Join([]string{c.prefix(), c.ReleasesURL, c.LatestURL, c.AssetURL, c.ChecksumURL}, "|")
}

// versionPattern keeps a pointer channel's version safe to put in a URL path.
var versionPattern = regexp.MustCompile(`^v?[0-9A-Za-z][0-9A-Za-z._+-]*$`)

// Latest returns the newest release of the channel for this platform.
func (c Channel) Latest(ctx context.Context) (Release, error) {
	if c.LatestURL == "" {
		return c.latestGitHub(ctx)
	}
	body, err := c.fetch(ctx, c.LatestURL, 4096)
	if err != nil {
		return Release{}, err
	}
	return c.Release(strings.TrimSpace(string(body)))
}

// Release returns a given version of a pointer channel. GitHub channels only resolve their latest release.
func (c Channel) Release(version string) (Release, error) {
	if c.LatestURL == "" || c.AssetURL == "" {
		return Release{}, fmt.Errorf("a specific version needs a pointer channel (LatestURL and AssetURL)")
	}
	if !versionPattern.MatchString(version) || strings.Contains(version, "..") {
		return Release{}, fmt.Errorf("invalid release version %q", version)
	}
	asset := assetName(c.prefix(), runtime.GOOS, runtime.GOARCH)
	fill := func(tpl string) string {
		return strings.NewReplacer("{version}", version, "{asset}", asset).Replace(tpl)
	}
	checksum := c.ChecksumURL
	if checksum == "" {
		checksum = c.AssetURL + ".sha256"
	}
	return Release{Version: version, AssetURL: fill(c.AssetURL), ChecksumURL: fill(checksum)}, nil
}

func (c Channel) latestGitHub(ctx context.Context) (Release, error) {
	rel, err := fetchGitHubRelease(ctx, c.client(), c.ReleasesURL)
	if err != nil {
		return Release{}, err
	}
	want := assetName(c.prefix(), runtime.GOOS, runtime.GOARCH)
	out := Release{Version: strings.TrimPrefix(rel.TagName, "v")}
	for _, a := range rel.Assets {
		switch a.Name {
		case want:
			out.AssetURL = a.BrowserDownloadURL
		case checksumsAsset:
			out.ChecksumURL = a.BrowserDownloadURL
		}
	}
	if out.AssetURL == "" {
		return Release{}, fmt.Errorf("no asset %q found in release %s", want, rel.TagName)
	}
	if out.ChecksumURL == "" {
		return Release{}, fmt.Errorf("release %s has no %s: refusing an unverified update", rel.TagName, checksumsAsset)
	}
	return out, nil
}

func (c Channel) fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	resp, err := get(ctx, c.client(), url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

func get(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	if resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp, nil
}

// expectedChecksum reads a checksum file: a bare hex digest, or sha256sum lines ("<hex>  [*]<name>").
func expectedChecksum(data []byte, asset string) (string, error) {
	var lines [][]string
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		if fields := strings.Fields(scanner.Text()); len(fields) > 0 {
			lines = append(lines, fields)
		}
	}
	for _, f := range lines {
		if len(f) == 1 && len(lines) == 1 || len(f) == 2 && strings.TrimPrefix(f[1], "*") == asset {
			if sum, err := hex.DecodeString(f[0]); err == nil && len(sum) == sha256.Size {
				return strings.ToLower(f[0]), nil
			}
			return "", fmt.Errorf("invalid checksum for %s", asset)
		}
	}
	return "", fmt.Errorf("no checksum for %s", asset)
}

// Install downloads the release, verifies its SHA-256 and replaces the running executable.
func (c Channel) Install(ctx context.Context, r Release) error {
	if r.ChecksumURL == "" {
		return fmt.Errorf("release %s has no checksum: refusing an unverified update", r.Version)
	}
	execPath, err := executable()
	if err != nil {
		return err
	}
	return c.install(ctx, r, execPath)
}

func (c Channel) install(ctx context.Context, r Release, execPath string) error {
	asset := assetName(c.prefix(), runtime.GOOS, runtime.GOARCH)
	sums, err := c.fetch(ctx, r.ChecksumURL, 1<<20)
	if err != nil {
		return err
	}
	want, err := expectedChecksum(sums, asset)
	if err != nil {
		return err
	}
	return downloadAndReplace(ctx, c.client(), r.AssetURL, want, execPath)
}

// Update installs the latest release and returns its version.
func (c Channel) Update(ctx context.Context) (string, error) {
	r, err := c.Latest(ctx)
	if err != nil {
		return "", err
	}
	if err := c.Install(ctx, r); err != nil {
		return "", err
	}
	return r.Version, nil
}

// checkCache remembers the last check of a channel, failures included.
type checkCache struct {
	Channel string    `json:"channel"`
	Checked time.Time `json:"checked"`
	Release Release   `json:"release"`
}

// CheckInterval spaces the checks of CheckLatest.
const CheckInterval = 24 * time.Hour

// CheckLatest returns the latest release and whether it is newer than currentVersion, reading the channel at most
// once per CheckInterval: the answer, or the failure, is cached in cachePath so an offline machine does not wait
// on every run. A currentVersion outside constraint (the server's required range, may be empty) bypasses the cache
// to look for the required release. A currentVersion that is not semver (a development build) never checks.
func CheckLatest(ctx context.Context, c Channel, currentVersion, constraint, cachePath string, now time.Time) (Release, bool, error) {
	current, err := semver.NewVersion(currentVersion)
	if err != nil {
		return Release{}, false, nil
	}
	outOfRange := false
	if constraint != "" {
		required, err := semver.NewConstraint(constraint)
		if err != nil {
			return Release{}, false, fmt.Errorf("invalid version constraint %q: %w", constraint, err)
		}
		outOfRange = !required.Check(current)
	}
	var cached checkCache
	if data, err := os.ReadFile(cachePath); err == nil {
		_ = json.Unmarshal(data, &cached)
	}
	age := now.Sub(cached.Checked)
	release := cached.Release
	if outOfRange || cached.Channel != c.key() || cached.Checked.IsZero() || age < 0 || age >= CheckInterval {
		var fetchErr error
		release, fetchErr = c.Latest(ctx)
		if data, err := json.Marshal(checkCache{Channel: c.key(), Checked: now, Release: release}); err == nil {
			if os.MkdirAll(filepath.Dir(cachePath), 0o700) == nil {
				_ = os.WriteFile(cachePath, data, 0o600)
			}
		}
		if fetchErr != nil {
			return Release{}, false, fetchErr
		}
	}
	latest, err := semver.NewVersion(release.Version)
	if err != nil {
		return release, false, nil
	}
	return release, latest.GreaterThan(current), nil
}

// GHRelease is the GitHub API release shape (subset).
type GHRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []GHAsset `json:"assets"`
}

// GHAsset is a GitHub release asset.
type GHAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// FetchLatestRelease fetches the latest release info from GitHub (or a custom base URL).
// downloadURL should be like "https://github.com/loopingz/webda.cli/releases" or empty for default.
func FetchLatestRelease(downloadURL string) (*GHRelease, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return fetchGitHubRelease(ctx, http.DefaultClient, downloadURL)
}

func fetchGitHubRelease(ctx context.Context, client *http.Client, downloadURL string) (*GHRelease, error) {
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", defaultGitHubRepo)
	if downloadURL != "" && !strings.Contains(downloadURL, "github.com/"+defaultGitHubRepo) {
		apiURL = strings.TrimRight(downloadURL, "/") + "/latest"
	}
	resp, err := get(ctx, client, apiURL)
	if err != nil {
		return nil, fmt.Errorf("cannot fetch release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var rel GHRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, fmt.Errorf("cannot parse release: %w", err)
	}
	return &rel, nil
}

// FindAssetURL finds the download URL for the current platform in a release.
func FindAssetURL(rel *GHRelease) (string, string, error) {
	want := AssetName(runtime.GOOS, runtime.GOARCH)
	for _, a := range rel.Assets {
		if a.Name == want {
			return a.BrowserDownloadURL, rel.TagName, nil
		}
	}
	return "", "", fmt.Errorf("no asset %q found in release %s", want, rel.TagName)
}

func executable() (string, error) {
	execPath, err := osExecutable()
	if err != nil {
		return "", fmt.Errorf("cannot determine executable path: %w", err)
	}
	execPath, err = evalSymlinks(execPath)
	if err != nil {
		return "", fmt.Errorf("cannot resolve symlinks: %w", err)
	}
	return execPath, nil
}

// DownloadAndReplace downloads the binary from url and replaces the running executable.
//
// Deprecated: it does not verify the download. Use Channel.Install.
func DownloadAndReplace(url string) error {
	execPath, err := executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	return downloadAndReplace(ctx, http.DefaultClient, url, "", execPath)
}

// downloadAndReplace writes url next to execPath, checks its SHA-256 against want (when set) and moves it over
// execPath.
func downloadAndReplace(ctx context.Context, client *http.Client, url, want, execPath string) error {
	resp, err := get(ctx, client, url)
	if err != nil {
		return fmt.Errorf("download failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Same directory as the executable: the rename stays on one filesystem.
	tmp, err := os.CreateTemp(filepath.Dir(execPath), ".webda-cli-update-*")
	if err != nil {
		return fmt.Errorf("cannot create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, sum), resp.Body)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("download write failed: %w", err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); want != "" && got != want {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s; the installed client was not changed", url, got, want)
	}
	if err := chmod(tmpPath, 0o755); err != nil {
		return fmt.Errorf("chmod failed: %w", err)
	}
	return replaceExecutable(tmpPath, execPath, runtime.GOOS)
}

// replaceExecutable moves next over execPath. Windows (goos) cannot overwrite a running executable but can rename
// it: the old one is moved aside to <execPath>.old, removed by the next update.
func replaceExecutable(next, execPath, goos string) error {
	if goos == "windows" {
		old := execPath + ".old"
		_ = os.Remove(old)
		if err := os.Rename(execPath, old); err != nil {
			return fmt.Errorf("cannot replace binary: %w", err)
		}
		if err := os.Rename(next, execPath); err != nil {
			_ = os.Rename(old, execPath)
			return fmt.Errorf("cannot replace binary: %w", err)
		}
		return nil
	}
	if err := os.Rename(next, execPath); err != nil {
		return fmt.Errorf("cannot replace binary: %w", err)
	}
	return nil
}

// Update performs the full update from the GitHub channel (downloadURL as Channel.ReleasesURL): fetch the
// release, find the asset, verify it against the release's checksums.txt and replace the executable.
// Returns the new version tag on success.
func Update(downloadURL string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c := Channel{ReleasesURL: downloadURL}
	r, err := c.Latest(ctx)
	if err != nil {
		return "", err
	}
	if err := c.Install(ctx, r); err != nil {
		return "", err
	}
	return "v" + r.Version, nil
}

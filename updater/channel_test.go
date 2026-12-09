package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// pointerServer publishes one release of the "tool" binaries: /latest, /<version>/<asset> and its .sha256.
func pointerServer(t *testing.T, version string, binary []byte, checksum string) (*httptest.Server, Channel, *atomic.Int32) {
	t.Helper()
	var latestReads atomic.Int32
	asset := assetName("tool", runtime.GOOS, runtime.GOARCH)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			latestReads.Add(1)
			fmt.Fprintln(w, version)
		case "/" + version + "/" + asset:
			_, _ = w.Write(binary)
		case "/" + version + "/" + asset + ".sha256":
			fmt.Fprintln(w, checksum)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := Channel{Prefix: "tool", LatestURL: srv.URL + "/latest", AssetURL: srv.URL + "/{version}/{asset}", Client: srv.Client()}
	return srv, c, &latestReads
}

func fakeExecutable(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPointerChannelInstallsVerifiedRelease(t *testing.T) {
	binary := []byte("new tool")
	_, c, _ := pointerServer(t, "1.2.0", binary, sha(binary))
	r, err := c.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.Version != "1.2.0" || !strings.HasSuffix(r.AssetURL, "/1.2.0/"+assetName("tool", runtime.GOOS, runtime.GOARCH)) || !strings.HasSuffix(r.ChecksumURL, ".sha256") {
		t.Fatalf("release = %+v", r)
	}
	exe := fakeExecutable(t)
	if err := c.install(context.Background(), r, exe); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "new tool" {
		t.Fatalf("binary = %q", got)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".webda-cli-update-*")); len(leftovers) != 0 {
		t.Fatalf("temp files left: %v", leftovers)
	}
}

func TestInstallRefusesChecksumMismatch(t *testing.T) {
	_, c, _ := pointerServer(t, "1.2.0", []byte("tampered"), strings.Repeat("0", 64))
	r, err := c.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	exe := fakeExecutable(t)
	if err := c.install(context.Background(), r, exe); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "old" {
		t.Fatalf("binary replaced: %q", got)
	}
}

func TestInstallRefusesMissingChecksum(t *testing.T) {
	if err := (Channel{}).Install(context.Background(), Release{Version: "1.0.0", AssetURL: "http://127.0.0.1:1/x"}); err == nil {
		t.Fatal("installed a release without checksum")
	}
}

func TestExpectedChecksum(t *testing.T) {
	sum := sha([]byte("x"))
	other := sha([]byte("y"))
	for _, c := range []struct {
		name, data string
		want       string
	}{
		{"bare digest", sum + "\n", sum},
		{"sha256sum listing", other + "  tool-linux-amd64\n" + sum + "  tool-darwin-arm64\n", sum},
		{"binary mode marker", sum + " *tool-darwin-arm64\n", sum},
		{"upper case", strings.ToUpper(sum), sum},
	} {
		got, err := expectedChecksum([]byte(c.data), "tool-darwin-arm64")
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
	for _, bad := range []string{"", "nothex", other + "  tool-linux-amd64\n", sum + "\n" + other + "\n"} {
		if got, err := expectedChecksum([]byte(bad), "tool-darwin-arm64"); err == nil {
			t.Errorf("accepted %q: %q", bad, got)
		}
	}
}

func TestPointerChannelRejectsUnsafeVersion(t *testing.T) {
	_, c, _ := pointerServer(t, "../../etc", nil, "")
	if _, err := c.Latest(context.Background()); err == nil {
		t.Fatal("accepted a path as version")
	}
	if _, err := c.Release("1.0.0/../../x"); err == nil {
		t.Fatal("accepted a path as version")
	}
	if _, err := (Channel{}).Release("1.0.0"); err == nil {
		t.Fatal("GitHub channel resolved a specific version")
	}
}

func TestGitHubChannelRequiresChecksums(t *testing.T) {
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	withChecksums := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assets := fmt.Sprintf(`{"name":%q,"browser_download_url":"https://example.com/%s"}`, asset, asset)
		if withChecksums {
			assets += `,{"name":"checksums.txt","browser_download_url":"https://example.com/checksums.txt"}`
		}
		fmt.Fprintf(w, `{"tag_name":"v2.0.0","assets":[%s]}`, assets)
	}))
	defer srv.Close()
	c := Channel{ReleasesURL: srv.URL, Client: srv.Client()}
	r, err := c.Latest(context.Background())
	if err != nil || r.Version != "2.0.0" || r.ChecksumURL != "https://example.com/checksums.txt" {
		t.Fatalf("release = %+v, %v", r, err)
	}
	withChecksums = false
	if _, err := c.Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "checksums.txt") {
		t.Fatalf("accepted a release without checksums: %v", err)
	}
}

func TestCheckLatestCachesForInterval(t *testing.T) {
	_, c, reads := pointerServer(t, "1.2.0", nil, "")
	cache := filepath.Join(t.TempDir(), "update-check.json")
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{now, now.Add(time.Hour), now.Add(23 * time.Hour)} {
		r, newer, err := CheckLatest(context.Background(), c, "1.1.0", "", cache, at)
		if err != nil || !newer || r.Version != "1.2.0" {
			t.Fatalf("CheckLatest = %+v, %v, %v", r, newer, err)
		}
	}
	if reads.Load() != 1 {
		t.Fatalf("channel read %d times within the interval", reads.Load())
	}
	if _, _, err := CheckLatest(context.Background(), c, "1.1.0", "", cache, now.Add(25*time.Hour)); err != nil || reads.Load() != 2 {
		t.Fatalf("not re-read after the interval: %d, %v", reads.Load(), err)
	}
	// Another channel does not reuse this channel's answer.
	other := c
	other.Prefix = "other"
	if _, _, err := CheckLatest(context.Background(), other, "1.1.0", "", cache, now.Add(25*time.Hour)); err != nil || reads.Load() != 3 {
		t.Fatalf("cache shared across channels: %d, %v", reads.Load(), err)
	}
}

func TestCheckLatestOutOfRangeBypassesCache(t *testing.T) {
	_, c, reads := pointerServer(t, "1.2.0", nil, "")
	cache := filepath.Join(t.TempDir(), "update-check.json")
	now := time.Now()
	for i := 0; i < 2; i++ {
		if _, newer, err := CheckLatest(context.Background(), c, "1.0.0", ">=1.1.0", cache, now); err != nil || !newer {
			t.Fatalf("CheckLatest: %v, %v", newer, err)
		}
	}
	if reads.Load() != 2 {
		t.Fatalf("a required update used the cache: %d reads", reads.Load())
	}
}

func TestCheckLatestCachesFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	c := Channel{Prefix: "tool", LatestURL: srv.URL + "/latest", AssetURL: srv.URL + "/{version}/{asset}", Client: srv.Client()}
	cache := filepath.Join(t.TempDir(), "update-check.json")
	now := time.Now()
	if _, _, err := CheckLatest(context.Background(), c, "1.0.0", "", cache, now); err == nil {
		t.Fatal("failure not reported")
	}
	srv.Close()
	if r, newer, err := CheckLatest(context.Background(), c, "1.0.0", "", cache, now.Add(time.Minute)); err != nil || newer || r.Version != "" {
		t.Fatalf("retried within the interval: %+v, %v, %v", r, newer, err)
	}
}

func TestCheckLatestSkipsDevelopmentBuilds(t *testing.T) {
	_, c, reads := pointerServer(t, "1.2.0", nil, "")
	for _, v := range []string{"dev", "main-8a9a1cb87", "f94c02a02e95"} {
		if _, newer, err := CheckLatest(context.Background(), c, v, ">=1.0.0", filepath.Join(t.TempDir(), "c.json"), time.Now()); err != nil || newer {
			t.Errorf("%s: newer=%v err=%v", v, newer, err)
		}
	}
	if reads.Load() != 0 {
		t.Fatalf("development builds read the channel %d times", reads.Load())
	}
}

package updater

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// withExecutable points the updater at path as the running executable for the test.
func withExecutable(t *testing.T, path string) {
	t.Helper()
	previous := osExecutable
	osExecutable = func() (string, error) { return path, nil }
	t.Cleanup(func() { osExecutable = previous })
}

// githubServer answers the release API with one release of the default binaries and serves them.
func githubServer(t *testing.T, binary []byte) *httptest.Server {
	t.Helper()
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			fmt.Fprintf(w, `{"tag_name":"v3.0.0","assets":[{"name":%q,"browser_download_url":"%s/bin"},{"name":"checksums.txt","browser_download_url":"%s/sums"}]}`, asset, srv.URL, srv.URL)
		case "/bin":
			_, _ = w.Write(binary)
		case "/sums":
			fmt.Fprintf(w, "%s  %s\n", sha(binary), asset)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUpdateInstallsVerifiedGitHubRelease(t *testing.T) {
	srv := githubServer(t, []byte("v3 binary"))
	exe := fakeExecutable(t)
	withExecutable(t, exe)
	tag, err := Update(srv.URL)
	if err != nil || tag != "v3.0.0" {
		t.Fatalf("Update = %q, %v", tag, err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "v3 binary" {
		t.Fatalf("binary = %q", got)
	}
}

func TestChannelUpdate(t *testing.T) {
	binary := []byte("pointer binary")
	_, c, _ := pointerServer(t, "1.3.0", binary, sha(binary))
	exe := fakeExecutable(t)
	withExecutable(t, exe)
	if v, err := c.Update(context.Background()); err != nil || v != "1.3.0" {
		t.Fatalf("Update = %q, %v", v, err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "pointer binary" {
		t.Fatalf("binary = %q", got)
	}
}

func TestUpdateFailures(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer down.Close()
	if _, err := Update(down.URL); err == nil {
		t.Error("Update: release lookup failure not reported")
	}
	c := Channel{Prefix: "tool", LatestURL: down.URL + "/latest", AssetURL: down.URL + "/{version}/{asset}", Client: down.Client()}
	if _, err := c.Update(context.Background()); err == nil {
		t.Error("Channel.Update: lookup failure not reported")
	}

	// The release resolves but its checksum cannot be fetched: nothing is installed.
	srv := githubServer(t, []byte("x"))
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest" {
			fmt.Fprintf(w, `{"tag_name":"v3.0.0","assets":[{"name":%q,"browser_download_url":"%s/bin"},{"name":"checksums.txt","browser_download_url":"%s/missing"}]}`, AssetName(runtime.GOOS, runtime.GOARCH), srv.URL, srv.URL)
		}
	}))
	defer broken.Close()
	exe := fakeExecutable(t)
	withExecutable(t, exe)
	if _, err := Update(broken.URL); err == nil {
		t.Error("Update: missing checksum not reported")
	}
	_, pc, _ := pointerServer(t, "1.3.0", []byte("x"), "not-a-digest")
	if _, err := pc.Update(context.Background()); err == nil {
		t.Error("Channel.Update: invalid checksum not reported")
	}
	if got, _ := os.ReadFile(exe); string(got) != "old" {
		t.Fatalf("binary replaced: %q", got)
	}
}

func TestInstallWithoutExecutable(t *testing.T) {
	previous := osExecutable
	defer func() { osExecutable = previous }()
	osExecutable = func() (string, error) { return "", errors.New("no executable") }
	if err := (Channel{}).Install(context.Background(), Release{Version: "1.0.0", ChecksumURL: "http://127.0.0.1:1/sums"}); err == nil {
		t.Error("Install without executable path")
	}
	if err := DownloadAndReplace("http://127.0.0.1:1/bin"); err == nil {
		t.Error("DownloadAndReplace without executable path")
	}
	if err := SelfReExec(); err == nil {
		t.Error("SelfReExec without executable path")
	}
	osExecutable = func() (string, error) { return filepath.Join(t.TempDir(), "missing", "tool"), nil }
	if _, err := executable(); err == nil {
		t.Error("unresolvable executable path accepted")
	}
}

func TestDownloadAndReplaceUnverified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("any")) }))
	defer srv.Close()
	exe := fakeExecutable(t)
	withExecutable(t, exe)
	if err := DownloadAndReplace(srv.URL); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "any" {
		t.Fatalf("binary = %q", got)
	}
}

func TestDownloadAndReplaceFailures(t *testing.T) {
	ctx := context.Background()
	payload := []byte("payload")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/short" {
			// Announce more than is sent: the copy fails.
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("short"))
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	missingDir := filepath.Join(t.TempDir(), "missing", "tool")
	if err := downloadAndReplace(ctx, srv.Client(), srv.URL, "", missingDir); err == nil || !strings.Contains(err.Error(), "temp file") {
		t.Errorf("unwritable directory: %v", err)
	}
	exe := fakeExecutable(t)
	if err := downloadAndReplace(ctx, srv.Client(), srv.URL+"/short", "", exe); err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Errorf("truncated download: %v", err)
	}
	previous := chmod
	chmod = func(string, fs.FileMode) error { return errors.New("read-only") }
	err := downloadAndReplace(ctx, srv.Client(), srv.URL, sha(payload), exe)
	chmod = previous
	if err == nil || !strings.Contains(err.Error(), "chmod") {
		t.Errorf("chmod failure: %v", err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "old" {
		t.Fatalf("binary replaced after a failure: %q", got)
	}
}

func TestReplaceExecutable(t *testing.T) {
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			dir := t.TempDir()
			exe := filepath.Join(dir, "tool")
			next := filepath.Join(dir, "next")
			for path, body := range map[string]string{exe: "old", next: "new", exe + ".old": "older"} {
				if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := replaceExecutable(next, exe, goos); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(exe); string(got) != "new" {
				t.Fatalf("binary = %q", got)
			}
			if goos == "windows" {
				if got, _ := os.ReadFile(exe + ".old"); string(got) != "old" {
					t.Fatalf("previous binary not kept aside: %q", got)
				}
			}
			// The next binary is gone: the replacement fails and, on Windows, the moved binary comes back.
			if err := replaceExecutable(next, exe, goos); err == nil {
				t.Fatal("replaced with a missing file")
			}
			if got, _ := os.ReadFile(exe); string(got) != "new" {
				t.Fatalf("binary lost after a failed replacement: %q", got)
			}
		})
	}
	// Windows: the running binary cannot be moved aside.
	dir := t.TempDir()
	if err := replaceExecutable(filepath.Join(dir, "next"), filepath.Join(dir, "missing"), "windows"); err == nil {
		t.Fatal("replaced a missing executable")
	}
}

func TestGitHubChannelFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/noasset/latest":
			fmt.Fprint(w, `{"tag_name":"v1.0.0","assets":[{"name":"checksums.txt","browser_download_url":"x"}]}`)
		case "/garbage/latest":
			fmt.Fprint(w, `not json`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	for _, base := range []string{"/noasset", "/garbage", "/error"} {
		if _, err := (Channel{ReleasesURL: srv.URL + base, Client: srv.Client()}).Latest(context.Background()); err == nil {
			t.Errorf("%s: no error", base)
		}
	}
}

func TestGetFailures(t *testing.T) {
	client := &http.Client{Timeout: time.Second}
	if _, err := get(context.Background(), client, "://bad url"); err == nil {
		t.Error("invalid URL accepted")
	}
	if _, err := get(context.Background(), client, "http://127.0.0.1:1/unreachable"); err == nil {
		t.Error("unreachable server accepted")
	}
}

func TestDefaultClientAndPrefix(t *testing.T) {
	c := Channel{}
	if c.client() == nil || c.client().Timeout != 5*time.Minute || c.prefix() != "webda-cli" {
		t.Fatalf("defaults: %v %q", c.client(), c.prefix())
	}
}

func TestCheckLatestInvalidConstraint(t *testing.T) {
	if _, _, err := CheckLatest(context.Background(), Channel{}, "1.0.0", "not a constraint", filepath.Join(t.TempDir(), "c.json"), time.Now()); err == nil {
		t.Fatal("invalid constraint accepted")
	}
}

func TestNeedsUpdateEdgeCases(t *testing.T) {
	if needs, err := NeedsUpdate("not-semver", ">=1.0.0"); needs || err != nil {
		t.Errorf("unparseable version: %v, %v", needs, err)
	}
	if _, err := NeedsUpdate("1.0.0", "not a constraint"); err == nil {
		t.Error("invalid constraint accepted")
	}
}

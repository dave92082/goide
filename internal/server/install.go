package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// RegistryURL is the Open VSX API of the Go by GoLand extension.
var RegistryURL = "https://open-vsx.org/api/JetBrains/goland-server"

var httpClient = http.DefaultClient

const (
	// A download fails when no data arrives for this long.
	stallTimeout = 2 * time.Minute
	maxMetadata  = 64 << 20
	lockFile     = ".lock"
)

// bundle is the extension's server-bundle.json. The extension on Open VSX does
// not contain the server; this file says where JetBrains publishes it.
type bundle struct {
	URL     string `json:"url"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`

	extension string // version of the extension, which differs from the server's
}

var (
	versionPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]*$`)
	sha256Pattern  = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// InstallLatest returns the home of the newest published server. It downloads
// the server unless current, or an earlier download, already is that build.
func InstallLatest(ctx context.Context, current string, progress io.Writer) (string, error) {
	check := startTask(progress, "checking Open VSX for the latest Go by GoLand", 0)
	b, err := latestBundle(ctx)
	check.stop()
	if err != nil {
		return "", fmt.Errorf("cannot find the latest Go by GoLand server: %w", err)
	}
	fmt.Fprintf(progress, "goide: latest is extension %s with server %s\n", b.extension, b.Version)
	if current != "" {
		if home, err := ResolveHome(current); err == nil && isBuild(home, b.Version) {
			fmt.Fprintln(progress, "goide: already up to date")
			return home, nil
		}
	}
	dir, err := installDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	unlock, err := lock(ctx, filepath.Join(dir, lockFile))
	if err != nil {
		return "", err
	}
	defer unlock()
	target := filepath.Join(dir, b.Version)
	if home, err := ResolveHome(target); err == nil {
		fmt.Fprintln(progress, "goide: already downloaded")
		return home, nil
	}

	tmp, err := os.MkdirTemp(dir, ".download-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	archive := filepath.Join(tmp, "archive")
	if err := b.download(ctx, archive, progress); err != nil {
		return "", fmt.Errorf("download of %s: %w", b.URL, err)
	}
	unpacked := filepath.Join(tmp, "server")
	if err := os.Mkdir(unpacked, 0o755); err != nil {
		return "", err
	}
	// The macOS archive is a zip file with symbolic links, which the tar of
	// macOS reads. The Linux archive is a tar.gz file.
	unpack := startTask(progress, "unpacking the server", 0)
	out, err := exec.CommandContext(ctx, "tar", "-xf", archive, "--strip-components=1", "-C", unpacked).CombinedOutput()
	took := unpack.stop()
	if err != nil {
		return "", fmt.Errorf("cannot unpack %s: %w: %s", b.URL, err, bytes.TrimSpace(out))
	}
	if _, err := ResolveHome(unpacked); err != nil {
		return "", fmt.Errorf("unexpected content of %s: %w", b.URL, err)
	}
	if err := os.RemoveAll(target); err != nil {
		return "", err
	}
	if err := os.Rename(unpacked, target); err != nil {
		return "", err
	}
	fmt.Fprintf(progress, "goide: unpacked in %s to %s\n", took, target)
	return target, nil
}

// PruneInstalls deletes the downloaded servers other than home. It leaves
// servers alone that goide did not download.
func PruneInstalls(ctx context.Context, home string, progress io.Writer) error {
	dir, err := installDir()
	if err != nil {
		return err
	}
	unlock, err := lock(ctx, filepath.Join(dir, lockFile))
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if path := filepath.Join(dir, e.Name()); e.IsDir() && path != home {
			fmt.Fprintf(progress, "goide: deleting old download %s\n", e.Name())
			errs = append(errs, os.RemoveAll(path))
		}
	}
	return errors.Join(errs...)
}

func installDir() (string, error) {
	if runtime.GOOS == "darwin" {
		dir, err := os.UserConfigDir()
		return filepath.Join(dir, "goide", "servers"), err
	}
	if dir := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "goide", "servers"), nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "goide", "servers"), err
}

// isBuild compares with build.txt, which adds a product code: ILS-271.5348.0.
func isBuild(home, version string) bool {
	build := Build(home)
	return build == version || strings.HasSuffix(build, "-"+version)
}

func targetPlatform() (string, error) {
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	if arch == "" || runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return "", fmt.Errorf("JetBrains publishes no server that goide can use on %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	return runtime.GOOS + "-" + arch, nil
}

func latestBundle(ctx context.Context) (bundle, error) {
	var b bundle
	platform, err := targetPlatform()
	if err != nil {
		return b, err
	}
	data, err := fetch(ctx, RegistryURL+"/"+platform+"/latest")
	if err != nil {
		return b, err
	}
	var release struct {
		Version string `json:"version"`
		Files   struct {
			Download string `json:"download"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &release); err != nil {
		return b, fmt.Errorf("answer of Open VSX: %w", err)
	}
	if release.Files.Download == "" {
		return b, fmt.Errorf("Open VSX lists no download for %s", platform)
	}
	vsix, err := fetch(ctx, release.Files.Download)
	if err != nil {
		return b, err
	}
	files, err := zip.NewReader(bytes.NewReader(vsix), int64(len(vsix)))
	if err != nil {
		return b, fmt.Errorf("%s: %w", release.Files.Download, err)
	}
	f, err := files.Open("extension/server-bundle.json")
	if err != nil {
		return b, fmt.Errorf("%s: %w", release.Files.Download, err)
	}
	defer f.Close()
	if err := json.NewDecoder(f).Decode(&b); err != nil {
		return b, fmt.Errorf("server-bundle.json: %w", err)
	}
	if !strings.HasPrefix(b.URL, "https://") || !versionPattern.MatchString(b.Version) || !sha256Pattern.MatchString(b.SHA256) {
		return b, fmt.Errorf("server-bundle.json has no valid url, version and sha256: %+v", b)
	}
	b.extension = release.Version
	return b, nil
}

func fetch(ctx context.Context, url string) ([]byte, error) {
	var buf bytes.Buffer
	err := get(ctx, url, func(size int64, body io.Reader) error {
		n, err := io.Copy(&buf, io.LimitReader(body, maxMetadata+1))
		if err == nil && n > maxMetadata {
			return fmt.Errorf("%s is larger than %d MB", url, maxMetadata>>20)
		}
		return err
	})
	return buf.Bytes(), err
}

func (b bundle) download(ctx context.Context, path string, progress io.Writer) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sum := sha256.New()
	var took time.Duration
	err = get(ctx, b.URL, func(size int64, body io.Reader) error {
		t := startTask(progress, "downloading server "+b.Version+" from JetBrains", size)
		_, err := io.Copy(io.MultiWriter(f, sum, t), body)
		took = t.stop()
		return err
	})
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); !strings.EqualFold(got, b.SHA256) {
		return fmt.Errorf("wrong checksum: got %s, want %s", got, b.SHA256)
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	fmt.Fprintf(progress, "goide: downloaded %s in %s, SHA-256 checksum is correct\n", megabytes(info.Size()), took)
	return f.Close()
}

// get passes the body of a successful answer to read. It gives up when the
// connection stalls, but does not limit the total time.
func get(ctx context.Context, url string, read func(size int64, body io.Reader) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(stallTimeout, func() { cancel(fmt.Errorf("no data for %s", stallTimeout)) })
	defer stall.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: %s", url, resp.Status)
		}
		err = read(resp.ContentLength, readerFunc(func(p []byte) (int, error) {
			n, err := resp.Body.Read(p)
			stall.Reset(stallTimeout)
			return n, err
		}))
	}
	if cause := context.Cause(ctx); err != nil && cause != nil {
		return cause
	}
	return err
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

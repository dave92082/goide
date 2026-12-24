package server

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// registry imitates Open VSX and the download site of JetBrains.
type registry struct {
	*httptest.Server
	version   string
	badSum    bool
	downloads int
}

func newRegistry(t *testing.T) *registry {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	platform, err := targetPlatform()
	if err != nil {
		t.Skip(err)
	}
	r := &registry{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/"+platform+"/latest", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.0.1", "files": map[string]string{"download": r.URL + "/vsix"}})
	})
	mux.HandleFunc("/vsix", func(w http.ResponseWriter, _ *http.Request) {
		sum := sha256.Sum256(serverArchive(t, r.version))
		if r.badSum {
			sum[0]++
		}
		z := zip.NewWriter(w)
		f, _ := z.Create("extension/server-bundle.json")
		_ = json.NewEncoder(f).Encode(bundle{URL: r.URL + "/server", Version: r.version, SHA256: hex.EncodeToString(sum[:])})
		_ = z.Close()
	})
	mux.HandleFunc("/server", func(w http.ResponseWriter, _ *http.Request) {
		r.downloads++
		_, _ = w.Write(serverArchive(t, r.version))
	})
	r.Server = httptest.NewTLSServer(mux)
	t.Cleanup(r.Close)
	oldURL, oldClient := RegistryURL, httpClient
	t.Cleanup(func() { RegistryURL, httpClient = oldURL, oldClient })
	RegistryURL, httpClient = r.URL+"/api", r.Client()
	return r
}

func serverArchive(t *testing.T, version string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range [][2]string{{"bin/lsp-router", ""}, {"bin/intellij-server", ""}, {"build.txt", "ILS-" + version + "\n"}} {
		if err := tw.WriteHeader(&tar.Header{Name: "goland-server-" + version + "/" + f[0], Mode: 0o755, Size: int64(len(f[1]))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(f[1]))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestInstallLatestUpgrades(t *testing.T) {
	r := newRegistry(t)
	install := func(current, version string, downloads int) string {
		t.Helper()
		r.version = version
		home, err := InstallLatest(t.Context(), current, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if got := Build(home); got != "ILS-"+version {
			t.Errorf("build %s, want %s", got, version)
		}
		if r.downloads != downloads {
			t.Errorf("%d downloads, want %d", r.downloads, downloads)
		}
		return home
	}
	first := install("", "1.9", 1)
	install(first, "1.9", 1)
	install("", "1.9", 1) // the configuration is lost, the download is not
	second := install(first, "1.10", 2)

	if err := PruneInstalls(t.Context(), second, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Errorf("the old server is still there: %v", err)
	}
	if _, err := ResolveHome(second); err != nil {
		t.Error(err)
	}
}

func TestInstallLatestKeepsOwnCopyOfLatest(t *testing.T) {
	r := newRegistry(t)
	r.version = "2.0"
	own := t.TempDir()
	for name, content := range map[string]string{"bin/lsp-router": "", "bin/intellij-server": "", "build.txt": "ILS-2.0"} {
		path := filepath.Join(own, "extension", "server", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	home, err := InstallLatest(t.Context(), own, io.Discard)
	if err != nil || home != filepath.Join(own, "extension", "server") || r.downloads != 0 {
		t.Errorf("got %s, %v after %d downloads", home, err, r.downloads)
	}
}

func TestInstallLatestRejectsWrongChecksum(t *testing.T) {
	r := newRegistry(t)
	r.version, r.badSum = "1.0", true
	if _, err := InstallLatest(t.Context(), "", io.Discard); err == nil || !strings.Contains(err.Error(), "wrong checksum") {
		t.Errorf("got %v, want a checksum error", err)
	}
	dir, err := installDir()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != lockFile {
			t.Errorf("%s was left behind", e.Name())
		}
	}
}

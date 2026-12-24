// Package server finds, configures, starts and stops the GoLand language
// server. One warm server runs per project; JetBrains' lsp-router, which ships
// with the server, starts it, shares it between calls, and lets it stop when
// it is idle.
package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Config is stored in the user's configuration directory.
type Config struct {
	// ServerHome is the directory that holds bin/lsp-router.
	ServerHome string `json:"serverHome,omitempty"`
	// AcceptedEULA is the hash of the agreement that the user accepted. A
	// server with a different agreement needs a new acceptance.
	AcceptedEULA string `json:"acceptedEula,omitempty"`
}

func configPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "goide", "config.json"), nil
}

// LoadConfig returns an empty Config when none is stored.
func LoadConfig() (Config, error) {
	var c Config
	path, err := configPath()
	if err != nil {
		return c, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Save writes the configuration and returns its path.
func (c Config) Save() (string, error) {
	path, err := configPath()
	if err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, append(data, '\n'), 0o644)
}

// ResolveHome accepts an unpacked VSIX, its extension directory, or the server
// directory itself.
func ResolveHome(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for _, sub := range []string{"", "server", "extension/server"} {
		home := filepath.Join(abs, filepath.FromSlash(sub))
		if isFile(filepath.Join(home, "bin", "lsp-router")) && isFile(filepath.Join(home, "bin", "intellij-server")) {
			return home, nil
		}
	}
	return "", fmt.Errorf("%s does not contain the Go by GoLand server (bin/lsp-router and bin/intellij-server)", dir)
}

// Home returns the server to use: GOIDE_SERVER, the configured one, or the
// newest one installed in a VS Code-compatible editor.
func (c Config) Home() (string, error) {
	if dir := os.Getenv("GOIDE_SERVER"); dir != "" {
		return ResolveHome(dir)
	}
	if c.ServerHome != "" {
		return ResolveHome(c.ServerHome)
	}
	if home := discover(); home != "" {
		return home, nil
	}
	return "", errors.New("no Go by GoLand server found; run: goide setup")
}

func discover() string {
	user, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	type install struct {
		home string
		mod  int64
	}
	var found []install
	for _, editor := range []string{".vscode", ".vscode-insiders", ".cursor", ".windsurf", ".vscode-oss"} {
		dirs, _ := filepath.Glob(filepath.Join(user, editor, "extensions", "jetbrains.goland-server-*"))
		for _, dir := range dirs {
			info, err := os.Stat(dir)
			if home, herr := ResolveHome(dir); err == nil && herr == nil {
				found = append(found, install{home, info.ModTime().UnixNano()})
			}
		}
	}
	if len(found) == 0 {
		return ""
	}
	sort.Slice(found, func(i, j int) bool { return found[i].mod > found[j].mod })
	return found[0].home
}

// EULA returns the path of the agreement and the hash that the server expects
// from a client whose user accepted it.
func EULA(home string) (path, hash string, err error) {
	path = filepath.Join(home, "EULA.txt")
	data, err := os.ReadFile(path)
	if err != nil {
		return path, "", err
	}
	sum := sha256.Sum256(data)
	return path, hex.EncodeToString(sum[:])[:16], nil
}

// Build returns the build number of the server.
func Build(home string) string {
	data, err := os.ReadFile(filepath.Join(home, "build.txt"))
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(data))
}

// StateDir holds the indexes, the logs and the lock of one project's server.
func StateDir(root string) (string, error) {
	base, err := stateBase()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(base, filepath.Base(root)+"-"+hex.EncodeToString(sum[:])[:10]), nil
}

func stateBase() (string, error) {
	if dir := os.Getenv("GOIDE_CACHE"); dir != "" {
		return filepath.Abs(dir)
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "goide"), nil
}

// FindRoot returns the project root for a directory: the go.work directory,
// else the git root, else the module directory.
func FindRoot(dir string) (string, error) {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	home, _ := os.UserHomeDir()
	var module, git string
	for d := dir; ; d = filepath.Dir(d) {
		if isFile(filepath.Join(d, "go.work")) {
			return d, nil
		}
		if module == "" && isFile(filepath.Join(d, "go.mod")) {
			module = d
		}
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil && git == "" && d != home {
			git = d
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	switch {
	case git != "" && (module == "" || within(git, module)):
		return git, nil
	case module != "":
		return module, nil
	}
	return "", fmt.Errorf("%s is not in a Go project (no go.work, go.mod or git repository); use --root", dir)
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

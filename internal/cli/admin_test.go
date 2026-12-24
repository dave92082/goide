package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/dave92082/goide/internal/server"
)

// The user has read the agreement of the current server. An upgrade in the
// same step could accept another one unread.
func TestAcceptEULADoesNotUpgrade(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GOIDE_SERVER", "")
	old := server.RegistryURL
	t.Cleanup(func() { server.RegistryURL = old })
	server.RegistryURL = "http://127.0.0.1:1"

	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bin/lsp-router", "bin/intellij-server", "EULA.txt"} {
		if err := os.WriteFile(filepath.Join(home, name), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := (server.Config{ServerHome: home}).Save(); err != nil {
		t.Fatal(err)
	}
	var out, errw bytes.Buffer
	if code := Run([]string{"setup", "--accept-eula"}, &out, &errw); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	cfg, err := server.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, hash, _ := server.EULA(home); cfg.ServerHome != home || cfg.AcceptedEULA != hash {
		t.Errorf("got %+v", cfg)
	}
}

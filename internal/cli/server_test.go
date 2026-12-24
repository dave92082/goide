package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dave92082/goide/internal/server"
)

var fixture = map[string]string{
	"go.mod": "module example.com/probe\n\ngo 1.24\n",
	"store/store.go": `package store

// Store loads names.
type Store interface{ Get(id string) string }

// Memory is a Store.
type Memory struct{}

// Get implements Store.
func (Memory) Get(id string) string { return id }
`,
	"api/api.go": `package api

import "example.com/probe/store"

func Handle(s store.Store) string { return s.Get("😀") }
`,
	"api/api_test.go": `package api

import (
	"testing"

	"example.com/probe/store"
)

func TestHandle(t *testing.T) {
	t.Run("one", func(t *testing.T) { Handle(store.Memory{}) })
}

func TestMention(t *testing.T) { _ = Handle }
`,
}

// TestWithServer runs against the real GoLand server that "goide setup"
// configured: GOIDE_INTEGRATION=1 go test ./internal/cli
func TestWithServer(t *testing.T) {
	if os.Getenv("GOIDE_INTEGRATION") == "" {
		t.Skip("set GOIDE_INTEGRATION=1 to run against the GoLand server")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range fixture {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GOIDE_CACHE", t.TempDir())
	t.Chdir(root)
	run := func(args ...string) string {
		var out, errw bytes.Buffer
		if code := Run(args, &out, &errw); code != 0 {
			t.Errorf("goide %s: exit %d: %s", strings.Join(args, " "), code, errw.String())
		}
		return out.String()
	}
	defer run("stop", "--purge")

	// Calls that race on a cold start must share one server.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); run("warmup") }()
	}
	wg.Wait()
	state, err := server.StateDir(root)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := exec.Command("ps", "-axww", "-o", "command=").Output()
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(ps), "--system-path "+state+" "); n != 1 {
		t.Errorf("%d servers run, want 1", n)
	}

	expect := func(out string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("no %q in:\n%s", want, out)
			}
		}
	}
	expect(run("usages", "Memory.Get"), "0 direct usages, 1 through interfaces", "via interface example.com/probe/store.Store.Get", "[Handle]")
	expect(run("callers", "Memory.Get", "--depth", "2"), "1 direct caller", "api.Handle", "api.TestHandle", "(function value, not a call)")
	expect(run("tests", "Memory.Get"), "TestHandle  api/api_test.go:9  (distance 2)\n", "TestMention  api/api_test.go:13  (distance 2; only through a function value")
	expect(run("impls", "Store"), "store.Memory")

	expect(run("rename", "Memory.Get", "Fetch"), "preview only")
	if src, _ := os.ReadFile("api/api.go"); string(src) != fixture["api/api.go"] {
		t.Errorf("the preview changed a file:\n%s", src)
	}
	expect(run("rename", "Memory.Get", "Fetch", "--apply"), "written")
	if out, err := exec.Command("go", "vet", "./...").CombinedOutput(); err != nil {
		t.Errorf("the renamed code does not compile: %s", out)
	}
	expect(run("usages", "Memory.Fetch"), "1 through interfaces")
}

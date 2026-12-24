// Package cli implements the goide commands. Each command takes symbols, not
// cursor positions, and prints compact text for an agent, or JSON.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/dave92082/goide/internal/gosrc"
	"github.com/dave92082/goide/internal/server"
)

type options struct {
	root       string
	json       bool
	limit      int
	lib        bool
	all        bool
	noTests    bool
	comments   bool
	depth      int
	apply      bool
	pick       string
	server     string
	acceptEULA bool
	purge      bool
}

// app is the state of one command.
type app struct {
	options
	ctx     context.Context
	out     io.Writer
	errw    io.Writer
	cwd     string
	tree    *gosrc.Tree
	session *server.Session
	filesMu sync.Mutex
	files   map[string]*gosrc.File
}

type command struct {
	name    string
	args    string
	help    string
	flags   []string
	minArgs int
	maxArgs int // -1 for any number
	project bool
	run     func(*app, []string) error
}

func commands() []command {
	return []command{
		{"symbols", "<text>", "find declarations by part of a name", []string{"limit", "lib"}, 1, 1, true, (*app).symbols},
		{"def", "<symbol>", "print the source and the doc of a declaration", []string{"limit"}, 1, 1, true, (*app).def},
		{"outline", "<file|dir|package>", "list the declarations of a file or a package", []string{"all", "limit"}, 1, 1, true, (*app).outline},
		{"usages", "<symbol>", "find usages, also those through interfaces", []string{"limit", "no-tests", "comments"}, 1, 1, true, (*app).usages},
		{"impls", "<symbol>", "find implementations of an interface, or interfaces of a type", []string{"limit", "lib"}, 1, 1, true, (*app).impls},
		{"callers", "<func>", "show who calls a function", []string{"depth", "limit", "no-tests"}, 1, 1, true, (*app).callers},
		{"callees", "<func>", "show what a function calls", []string{"limit"}, 1, 1, true, (*app).callees},
		{"tests", "<symbol>", "find the tests that reach a symbol, with the go test command", []string{"depth", "limit"}, 1, 1, true, (*app).tests},
		{"check", "[file|dir|dir/...]", "run GoLand inspections; default: files changed in git", []string{"all", "limit"}, 0, -1, true, (*app).check},
		{"fix", "<file.go:LINE>", "list quick-fixes on a line; preview or apply one", []string{"pick", "apply", "limit"}, 1, 1, true, (*app).fix},
		{"rename", "<symbol> <new name>", "rename everywhere; preview unless --apply", []string{"apply", "limit"}, 2, 2, true, (*app).rename},
		{"warmup", "", "start the server and index the project", nil, 0, 0, true, (*app).warmup},
		{"status", "", "show the server, the projects and their memory", nil, 0, 0, false, (*app).status},
		{"stop", "", "stop the server of this project", []string{"all", "purge"}, 0, 0, false, (*app).stop},
		{"setup", "", "download or upgrade the server, or choose one; accept its agreement", []string{"server", "accept-eula"}, 0, 0, false, (*app).setup},
	}
}

func (o *options) register(fs *flag.FlagSet, cmd command) {
	fs.StringVar(&o.root, "root", os.Getenv("GOIDE_ROOT"), "project root (default: go.work directory, git root or module)")
	fs.BoolVar(&o.json, "json", false, "print JSON")
	for _, name := range cmd.flags {
		switch name {
		case "limit":
			fs.IntVar(&o.limit, name, map[bool]int{true: 300, false: 50}[cmd.name == "def" || cmd.name == "outline"], "maximum number of results or lines")
		case "lib":
			fs.BoolVar(&o.lib, name, false, "include dependencies and the standard library")
		case "all":
			fs.BoolVar(&o.all, name, false, map[string]string{
				"outline": "include unexported names of dependencies, and tests",
				"check":   "include hints, not only errors and warnings",
				"stop":    "every project",
			}[cmd.name])
		case "no-tests":
			fs.BoolVar(&o.noTests, name, false, "leave out _test.go files")
		case "comments":
			fs.BoolVar(&o.comments, name, false, "include mentions in comments")
		case "depth":
			def := 1
			if cmd.name == "tests" {
				def = 8
			}
			fs.IntVar(&o.depth, name, def, "levels of callers to follow")
		case "apply":
			fs.BoolVar(&o.apply, name, false, "write the changes to disk")
		case "pick":
			fs.StringVar(&o.pick, name, "", "number or title of the fix")
		case "server":
			fs.StringVar(&o.server, name, "", "use this unpacked Go by GoLand extension or server instead of a download")
		case "accept-eula":
			fs.BoolVar(&o.acceptEULA, name, false, "confirm that you read and accept the JetBrains agreement of the current server; does not upgrade")
		case "purge":
			fs.BoolVar(&o.purge, name, false, "also delete the indexes")
		}
	}
}

// usageError marks a wrong command line.
type usageError struct{ error }

// Run executes one command and returns the exit code: 0 for an answer, 1 for a
// failure, 2 for a wrong command line.
func Run(args []string, out, errw io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		printHelp(out)
		return 0
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	a := &app{ctx: ctx, out: out, errw: errw, files: map[string]*gosrc.File{}}
	err := a.execute(args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(errw, "goide:", err)
		if errors.As(err, &usageError{}) {
			return 2
		}
		return 1
	}
	return 0
}

func (a *app) execute(args []string) error {
	list := commands()
	i := slices.IndexFunc(list, func(c command) bool { return c.name == args[0] })
	if i < 0 {
		return usageError{fmt.Errorf("unknown command %q; run: goide help", args[0])}
	}
	cmd := list[i]
	fs := flag.NewFlagSet(cmd.name, flag.ContinueOnError)
	fs.SetOutput(a.errw)
	fs.Usage = func() {
		fmt.Fprintf(a.errw, "goide %s %s\n  %s\n", cmd.name, cmd.args, cmd.help)
		fs.PrintDefaults()
	}
	a.options.register(fs, cmd)
	pos, err := parseMixed(fs, args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err}
	}
	if len(pos) < cmd.minArgs || cmd.maxArgs >= 0 && len(pos) > cmd.maxArgs {
		return usageError{fmt.Errorf("usage: goide %s %s", cmd.name, cmd.args)}
	}
	if a.limit < 0 || a.depth < 0 {
		return usageError{errors.New("--limit and --depth cannot be negative")}
	}

	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	if a.cwd, err = filepath.EvalSymlinks(wd); err != nil {
		return err
	}
	if cmd.project {
		root, err := a.projectRoot()
		if err != nil {
			return err
		}
		if a.tree, err = gosrc.Walk(root); err != nil {
			return err
		}
	}
	defer func() {
		if a.session != nil {
			a.session.Close()
		}
	}()
	return cmd.run(a, pos)
}

// parseMixed accepts flags before and after the positional arguments.
func parseMixed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func (a *app) projectRoot() (string, error) {
	if a.root != "" {
		abs, err := filepath.Abs(a.root)
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(abs)
	}
	return server.FindRoot(a.cwd)
}

// connect attaches to the GoLand server on the first use.
func (a *app) connect() (*server.Session, error) {
	if a.session != nil {
		return a.session, nil
	}
	s, err := server.Connect(a.ctx, a.tree.Root, a.tree.Changed, a.errw)
	if err != nil {
		return nil, err
	}
	a.session = s
	for _, p := range s.Problems() {
		fmt.Fprintln(a.errw, "goide: warning:", p)
	}
	return s, nil
}

func (a *app) call(method string, params, out any) error {
	s, err := a.connect()
	if err != nil {
		return err
	}
	return s.Call(a.ctx, method, params, out)
}

// file parses a file once per command.
func (a *app) file(path string) *gosrc.File {
	a.filesMu.Lock()
	defer a.filesMu.Unlock()
	f, ok := a.files[path]
	if !ok {
		f, _ = gosrc.Parse(path)
		a.files[path] = f
	}
	return f
}

// inProject reports whether a path is a file of the project, not of a
// dependency.
func (a *app) inProject(path string) bool {
	rel, err := filepath.Rel(a.tree.Root, path)
	return err == nil && filepath.IsLocal(rel) && !strings.Contains("/"+filepath.ToSlash(rel), "/vendor/")
}

// rel shortens a project path for the output. The result works from the
// current directory.
func (a *app) rel(path string) string {
	if a.tree != nil && !a.inProject(path) {
		return path
	}
	if rel, err := filepath.Rel(a.cwd, path); err == nil {
		return rel
	}
	return path
}

func (a *app) printf(format string, args ...any) { fmt.Fprintf(a.out, format, args...) }

func (a *app) printJSON(v any) error {
	enc := json.NewEncoder(a.out)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// more prints how many results the limit hides.
func (a *app) more(total int) {
	if hidden := total - a.limit; hidden > 0 {
		a.printf("... %d more; use --limit %d\n", hidden, total)
	}
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, word)
	}
	if strings.HasSuffix(word, "y") {
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(word, "y"))
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func printHelp(w io.Writer) {
	fmt.Fprint(w, `goide - GoLand code intelligence for the command line and for coding agents

Usage: goide <command> [arguments] [flags]

`)
	for _, c := range commands() {
		fmt.Fprintf(w, "  %-32s %s\n", strings.TrimSpace(c.name+" "+c.args), c.help)
	}
	fmt.Fprint(w, `
A <symbol> is one of:
  Name   Type.Member   pkg.Name   pkg.Type.Member   import/path.Type.Member
  file.go:Name         limits the search to one file
  file.go:LINE:ident   any identifier, also a local variable

All commands accept --json and --root. "goide <command> -h" lists the other flags.
symbols, def and outline of the project answer without the server.

Environment: GOIDE_SERVER, GOIDE_ROOT, GOIDE_CACHE, GOIDE_IDLE_TIMEOUT (default 30m),
IJ_JAVA_OPTIONS (for example -Xmx4g for a very large project)
`)
}

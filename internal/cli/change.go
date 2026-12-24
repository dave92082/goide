package cli

import (
	"context"
	"errors"
	"fmt"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dave92082/goide/internal/gosrc"
	"github.com/dave92082/goide/internal/lsp"
)

// severities are indexed by the LSP severity.
var severities = []string{"", "error", "warning", "info", "hint"}

type problem struct {
	File     string   `json:"file"`
	Line     int      `json:"line"`
	Col      int      `json:"col"`
	Severity string   `json:"severity"`
	Message  string   `json:"message"`
	Code     string   `json:"code,omitempty"`
	Fixes    []string `json:"fixes,omitempty"`
}

func (a *app) diagnostics(path string) ([]lsp.Diagnostic, error) {
	var report struct {
		Items []lsp.Diagnostic `json:"items"`
	}
	params := map[string]any{"textDocument": lsp.TextDocument{URI: lsp.URI(path)}}
	if err := a.call("textDocument/diagnostic", params, &report); err != nil {
		return nil, fmt.Errorf("%s: %w", a.rel(path), err)
	}
	return report.Items, nil
}

func (a *app) check(args []string) error {
	files, err := a.checkedFiles(args)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		if a.json {
			return a.printJSON(map[string]any{"files": 0, "problems": []problem{}})
		}
		a.printf("no Go files changed in git; name a file or a directory to check\n")
		return nil
	}
	if _, err := a.connect(); err != nil {
		return err
	}
	results := make([][]lsp.Diagnostic, len(files))
	if err := each(len(files), func(i int) (err error) {
		results[i], err = a.diagnostics(files[i])
		return err
	}); err != nil {
		return err
	}

	compiles := a.compiled(files, results)
	problems := []problem{}
	disproved := 0
	counts := make([]int, len(severities))
	hidden := 0
	for i, items := range results {
		for _, d := range items {
			sev := d.Severity
			if sev < 1 || sev >= len(severities) {
				sev = 3
			}
			if sev == 1 && compiles[files[i]] {
				disproved++
				continue
			}
			if sev > 2 && !a.all {
				hidden++
				continue
			}
			counts[sev]++
			p := problem{
				File: a.rel(files[i]), Line: d.Range.Start.Line + 1, Col: d.Range.Start.Character + 1,
				Severity: severities[sev], Message: strings.Join(strings.Fields(d.Message), " "), Fixes: fixNames(d),
			}
			if d.Code != nil {
				p.Code = fmt.Sprint(d.Code)
			}
			problems = append(problems, p)
		}
	}
	order := map[string]int{"error": 0, "warning": 1, "info": 2, "hint": 3}
	sort.SliceStable(problems, func(i, j int) bool {
		x, y := problems[i], problems[j]
		switch {
		case x.Severity != y.Severity:
			return order[x.Severity] < order[y.Severity]
		case x.File != y.File:
			return x.File < y.File
		}
		return x.Line < y.Line
	})
	shown := problems[:min(len(problems), a.limit)]
	if a.json {
		return a.printJSON(map[string]any{"files": len(files), "total": len(problems), "problems": shown, "hidden": hidden, "disprovedErrors": disproved})
	}
	for _, p := range shown {
		fixes := ""
		if len(p.Fixes) > 0 {
			fixes = "  fixes: " + strings.Join(p.Fixes, "; ")
		}
		a.printf("%s:%d:%d  %s  %s  [%s]%s\n", p.File, p.Line, p.Col, p.Severity, clip(p.Message, 300), p.Code, fixes)
	}
	a.more(len(problems))
	a.printf("%s checked: %s, %s", plural(len(files), "file"), plural(counts[1], "error"), plural(counts[2], "warning"))
	if hidden > 0 {
		a.printf("; %s left out, use --all", plural(hidden, "hint"))
	}
	a.printf("\n")
	if disproved > 0 {
		a.printf("%s of GoLand left out, because the Go compiler accepts the code\n", plural(disproved, "error"))
	}
	return nil
}

// compiled returns the files with GoLand errors that the Go compiler accepts.
// The preview server reports false errors, for example for some generic code.
func (a *app) compiled(files []string, results [][]lsp.Diagnostic) map[string]bool {
	suspects := map[string][]string{}
	for i, items := range results {
		if slices.ContainsFunc(items, func(d lsp.Diagnostic) bool { return d.Severity == 1 }) && gosrc.Builds(files[i]) {
			suspects[dirOf(files[i])] = append(suspects[dirOf(files[i])], files[i])
		}
	}
	dirs := slices.Collect(maps.Keys(suspects))
	ok := make([]bool, len(dirs))
	_ = each(len(dirs), func(i int) error {
		ctx, cancel := context.WithTimeout(a.ctx, 3*time.Minute)
		defer cancel()
		// One cheap analyzer: the point is that vet compiles the package and
		// its tests first.
		cmd := exec.CommandContext(ctx, "go", "vet", "-atomic", ".")
		cmd.Dir = dirs[i]
		ok[i] = cmd.Run() == nil
		return nil
	})
	out := map[string]bool{}
	for i, dir := range dirs {
		for _, f := range suspects[dir] {
			out[f] = ok[i]
		}
	}
	return out
}

func fixNames(d lsp.Diagnostic) []string {
	var data struct {
		Fixes []struct {
			Name string `json:"name"`
		} `json:"fixes"`
	}
	if len(d.Data) == 0 || jsonDecode(d.Data, &data) != nil {
		return nil
	}
	var out []string
	for _, f := range data.Fixes {
		out = append(out, f.Name)
	}
	return out
}

func (a *app) checkedFiles(args []string) ([]string, error) {
	if len(args) == 0 {
		return a.changedFiles()
	}
	var out []string
	seen := map[string]bool{}
	add := func(files []string) {
		for _, f := range files {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	for _, arg := range args {
		dir, recursive := strings.CutSuffix(filepath.ToSlash(arg), "/...")
		path, err := a.existing(dir)
		if err != nil {
			return nil, err
		}
		if !a.inProject(path) {
			return nil, fmt.Errorf("%s is outside the project %s", arg, a.tree.Root)
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		var files []string
		switch {
		case !info.IsDir():
			if !strings.HasSuffix(path, ".go") {
				return nil, fmt.Errorf("%s is not a Go file", arg)
			}
			files = []string{path}
		case recursive:
			for _, f := range a.tree.Files {
				if strings.HasPrefix(f, path+string(filepath.Separator)) {
					files = append(files, f)
				}
			}
		default:
			files = gosrc.GoFiles(path)
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("no Go files in %s", arg)
		}
		add(files)
	}
	return out, nil
}

// changedFiles lists the Go files that differ from the last commit.
func (a *app) changedFiles() ([]string, error) {
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = a.tree.Root
		out, err := cmd.Output()
		return string(out), err
	}
	top, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return nil, errors.New("the project is not a git repository; name the files or directories to check")
	}
	status, err := git("status", "--porcelain", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}
	known := map[string]bool{}
	for _, f := range a.tree.Files {
		known[f] = true
	}
	var out []string
	for _, entry := range strings.Split(status, "\x00") {
		if len(entry) > 3 {
			if path := filepath.Join(strings.TrimSpace(top), entry[3:]); known[path] {
				out = append(out, path)
			}
		}
	}
	return out, nil
}

func (a *app) fix(args []string) error {
	q, err := gosrc.ParseQuery(args[0])
	if err != nil || q.Line == 0 {
		return usageError{errors.New("usage: goide fix <file.go:LINE> [--pick N] [--apply]")}
	}
	path, err := a.existing(q.File)
	if err != nil {
		return err
	}
	if !a.inProject(path) {
		return fmt.Errorf("%s is outside the project", q.File)
	}
	items, err := a.diagnostics(path)
	if err != nil {
		return err
	}
	var here []lsp.Diagnostic
	for _, d := range items {
		if d.Range.Start.Line <= q.Line-1 && q.Line-1 <= d.Range.End.Line {
			here = append(here, d)
		}
	}
	actions := []lsp.CodeAction{}
	if len(here) > 0 {
		if err := a.call("textDocument/codeAction", map[string]any{
			"textDocument": lsp.TextDocument{URI: lsp.URI(path)},
			"range":        here[0].Range,
			"context":      map[string]any{"diagnostics": here, "only": []string{"quickfix"}},
		}, &actions); err != nil {
			return err
		}
	}
	place := fmt.Sprintf("%s:%d", a.rel(path), q.Line)
	if a.pick == "" {
		if a.apply {
			return usageError{errors.New("--apply needs --pick")}
		}
		return a.listFixes(place, here, actions)
	}

	action, err := pickAction(actions, a.pick)
	if err != nil {
		return fmt.Errorf("%s: %w", place, err)
	}
	edit := action.Edit
	if edit == nil {
		if action.Command == nil {
			return fmt.Errorf("the fix %q has no edit", action.Title)
		}
		if edit, err = a.commandEdit(*action.Command); err != nil {
			return fmt.Errorf("the fix %q: %w", action.Title, err)
		}
	}
	return a.finish(action.Title, *edit, nil)
}

func (a *app) listFixes(place string, here []lsp.Diagnostic, actions []lsp.CodeAction) error {
	titles := []string{}
	for _, x := range actions {
		titles = append(titles, x.Title)
	}
	messages := []string{}
	for _, d := range here {
		messages = append(messages, d.Message)
	}
	if a.json {
		return a.printJSON(map[string]any{"place": place, "problems": messages, "fixes": titles})
	}
	if len(here) == 0 {
		a.printf("%s  no problems on this line\n", place)
		return nil
	}
	for _, m := range messages {
		a.printf("%s  %s\n", place, m)
	}
	for i, title := range titles {
		a.printf("  %d  %s\n", i+1, title)
	}
	if len(titles) == 0 {
		a.printf("  no quick-fixes\n")
	} else {
		a.printf("preview one with: goide fix %s --pick N\n", place)
	}
	return nil
}

func pickAction(actions []lsp.CodeAction, pick string) (lsp.CodeAction, error) {
	if n, err := strconv.Atoi(pick); err == nil {
		if n < 1 || n > len(actions) {
			return lsp.CodeAction{}, fmt.Errorf("no fix %d; there are %d", n, len(actions))
		}
		return actions[n-1], nil
	}
	for _, x := range actions {
		if strings.EqualFold(x.Title, pick) {
			return x, nil
		}
	}
	return lsp.CodeAction{}, fmt.Errorf("no fix with the title %q", pick)
}

// commandEdit runs a server command and captures the edit that the server
// sends back, without applying it.
func (a *app) commandEdit(c lsp.Command) (*lsp.WorkspaceEdit, error) {
	s, err := a.connect()
	if err != nil {
		return nil, err
	}
	edits := make(chan lsp.WorkspaceEdit, 1)
	s.OnEdit(func(e lsp.WorkspaceEdit) bool {
		select {
		case edits <- e:
		default:
		}
		return false
	})
	defer s.OnEdit(nil)
	callErr := a.call("workspace/executeCommand", c, nil)
	select {
	case e := <-edits:
		return &e, nil
	default:
	}
	if callErr != nil {
		return nil, callErr
	}
	return nil, errors.New("it changes no code, or it needs an editor")
}

func (a *app) rename(args []string) error {
	name := args[1]
	if !token.IsIdentifier(name) {
		return usageError{fmt.Errorf("%q is not a Go identifier", name)}
	}
	t, err := a.resolve(args[0])
	if err != nil {
		return err
	}
	if !a.inProject(t.file) {
		return fmt.Errorf("%s is declared outside the project, in %s", t.title(), t.file)
	}
	if t.name == name {
		return fmt.Errorf("%s already has this name", t.title())
	}
	if t.Decl != nil {
		for _, f := range gosrc.Scan(gosrc.GoFiles(dirOf(t.file)), nil) {
			for _, d := range f.Decls {
				if d.Name == name && d.Container == t.Container && d.Package == t.Package {
					return fmt.Errorf("%s already exists at %s:%d", d.Qualified(), a.rel(d.File), d.Line)
				}
			}
		}
	}
	// A rename from an old index would miss usages, so this waits until the
	// server and the disk agree.
	if _, _, err := a.references(t); err != nil {
		return err
	}
	params := t.position()
	params.NewName = name
	var edit lsp.WorkspaceEdit
	if err := a.call("textDocument/rename", params, &edit); err != nil {
		return err
	}
	return a.finish(fmt.Sprintf("rename %s to %s", t.title(), name), edit, func(files map[string][]lsp.TextEdit) (string, error) {
		others := 0
		for path, edits := range files {
			if dirOf(path) != dirOf(t.file) {
				others++
			}
			var locs []lsp.Location
			for _, e := range edits {
				locs = append(locs, lsp.Location{URI: lsp.URI(path), Range: e.Range})
			}
			if a.stale(locs, t.name) {
				return "", fmt.Errorf("the index of %s is older than the file; run the command again", a.rel(path))
			}
		}
		if t.Decl != nil && exported(t.name) && !exported(name) && others > 0 {
			return fmt.Sprintf("%s is not exported, but %s in other packages use it", name, plural(others, "file")), nil
		}
		return "", nil
	})
}

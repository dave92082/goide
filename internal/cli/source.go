package cli

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/dave92082/goide/internal/gosrc"
	"github.com/dave92082/goide/internal/lsp"
)

// rank orders declarations: exact names, then prefixes, then the rest; tests
// and members last in each group.
func rank(decls []gosrc.Decl, text string) {
	low := strings.ToLower(text)
	score := func(d gosrc.Decl) int {
		name, n := strings.ToLower(d.Name), 0
		switch {
		case d.Name == text:
		case name == low:
			n = 10
		case strings.HasPrefix(name, low):
			n = 20
		default:
			n = 30
		}
		if d.IsTest() {
			n += 4
		}
		if d.Kind == "field" {
			n += 2
		} else if d.Container != "" {
			n++
		}
		return n
	}
	sort.SliceStable(decls, func(i, j int) bool { return score(decls[i]) < score(decls[j]) })
}

func (a *app) symbols(args []string) error {
	text := args[0]
	name := text[strings.LastIndexAny(text, "./")+1:]
	if name == "" {
		return usageError{fmt.Errorf("%q has no name to search for", text)}
	}
	var found []gosrc.Decl
	for _, d := range a.tree.Search(name) {
		if name == text || strings.Contains(strings.ToLower(unique(d)+" "+d.Qualified()), strings.ToLower(text)) {
			found = append(found, d)
		}
	}
	// GoLand adds camel-case matches and dependencies. It returns 200 results
	// at most, so its answer alone can miss names of the project.
	if a.lib || len(found) == 0 {
		var syms []lsp.Symbol
		if err := a.call("workspace/symbol", map[string]string{"query": text}, &syms); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, d := range found {
			seen[fmt.Sprint(d.File, d.Line, d.Name)] = true
		}
		for _, s := range syms {
			t := a.targetAt(s.Location)
			if t.Decl == nil || !a.lib && !a.inProject(t.file) || seen[fmt.Sprint(t.file, t.line, t.name)] {
				continue
			}
			d := *t.Decl
			d.ImportPath = s.ContainerName
			found = append(found, d)
		}
	}
	found = gosrc.Pick(found)
	rank(found, name)
	shown := found[:min(len(found), a.limit)]
	if a.json {
		return a.printJSON(map[string]any{"total": len(found), "symbols": a.relDecls(shown)})
	}
	if len(found) == 0 {
		a.printf("no symbols match %q%s\n", text, map[bool]string{false: " in the project; try --lib", true: ""}[a.lib])
		return nil
	}
	for _, d := range shown {
		a.printf("%s  %s:%d  %s\n", d.Qualified(), a.rel(d.File), d.Line, clip(d.Signature, 140))
	}
	a.more(len(found))
	return nil
}

func (a *app) relDecls(decls []gosrc.Decl) []gosrc.Decl {
	out := make([]gosrc.Decl, len(decls))
	for i, d := range decls {
		d.File = a.rel(d.File)
		out[i] = d
	}
	return out
}

func (a *app) def(args []string) error {
	t, err := a.resolve(args[0])
	if err != nil {
		return err
	}
	f := a.file(t.file)
	if f == nil {
		return fmt.Errorf("cannot read %s", t.file)
	}
	if t.Decl == nil {
		return a.defLocal(t, f)
	}
	var methods []gosrc.Decl
	if t.Container == "" && (t.Kind == "struct" || t.Kind == "type") {
		methods = a.methods(*t.Decl)
	}
	end := min(t.EndLine, t.DocLine+max(a.limit, 1)-1)
	source := f.Source(t.DocLine, end)
	if a.json {
		return a.printJSON(map[string]any{
			"symbol": a.relDecls([]gosrc.Decl{*t.Decl})[0], "source": source,
			"truncated": end < t.EndLine, "methods": a.relDecls(methods),
		})
	}
	a.printf("%s  %s  %s:%d-%d\n%s\n", unique(*t.Decl), t.Kind, a.rel(t.file), t.DocLine, t.EndLine, source)
	if end < t.EndLine {
		a.printf("... %d more lines; use --limit %d\n", t.EndLine-end, t.EndLine-t.DocLine+1)
	}
	if len(methods) > 0 {
		a.printf("\n%s:\n", plural(len(methods), "method"))
		for _, m := range methods {
			a.printf("  %s:%d  %s\n", a.rel(m.File), m.Line, clip(m.Signature, 160))
		}
	}
	return nil
}

// defLocal describes a name inside a function, with its type.
func (a *app) defLocal(t target, f *gosrc.File) error {
	var hover struct {
		Contents struct {
			Value string `json:"value"`
		} `json:"contents"`
	}
	if err := a.call("textDocument/hover", t.position(), &hover); err != nil {
		return err
	}
	text := strings.TrimSpace(f.Line(t.line))
	info := strings.TrimSpace(strings.NewReplacer("````go\n", "", "\n````", "", "```go\n", "", "\n```", "").Replace(hover.Contents.Value))
	if a.json {
		return a.printJSON(map[string]any{"name": t.name, "file": a.rel(t.file), "line": t.line, "text": text, "info": info})
	}
	a.printf("%s  %s:%d\n%s\n", t.name, a.rel(t.file), t.line, text)
	if info != "" {
		a.printf("%s\n", info)
	}
	return nil
}

func (a *app) methods(d gosrc.Decl) []gosrc.Decl {
	var out []gosrc.Decl
	for _, f := range gosrc.Scan(gosrc.GoFiles(dirOf(d.File)), nil) {
		for _, m := range f.Decls {
			if m.Kind == "method" && m.Container == d.Name && m.Package == d.Package && (d.IsTest() || !m.IsTest()) {
				out = append(out, m)
			}
		}
	}
	return gosrc.Pick(out)
}

func (a *app) outline(args []string) error {
	arg := args[0]
	var files []string
	tests, exportedOnly := a.all, false
	if path, err := a.existing(arg); err == nil {
		if info, serr := os.Stat(path); serr == nil && info.IsDir() {
			files = gosrc.GoFiles(path)
		} else {
			files, tests = []string{path}, true
		}
	} else if dirs := a.packageDirs(arg); len(dirs) == 1 {
		files = gosrc.GoFiles(dirs[0])
		exportedOnly = !a.inProject(dirs[0]) && !a.all
	} else if len(dirs) > 1 {
		for i := range dirs {
			dirs[i] = a.rel(dirs[i])
		}
		return fmt.Errorf("%q means %d packages; use one of:\n  %s", arg, len(dirs), strings.Join(dirs, "\n  "))
	} else {
		return fmt.Errorf("%q is not a file, a directory or a package of the project or its dependencies", arg)
	}

	var decls []gosrc.Decl
	for _, f := range gosrc.Scan(files, nil) {
		for _, d := range f.Decls {
			if d.IsTest() && !tests || exportedOnly && (!exported(d.Name) || d.Container != "" && !exported(d.Container)) {
				continue
			}
			decls = append(decls, d)
		}
	}
	if len(files) > 1 {
		decls = gosrc.Pick(decls)
	}
	if len(decls) == 0 {
		return fmt.Errorf("no declarations in %s", arg)
	}
	members := map[string][]gosrc.Decl{}
	types := map[string]bool{}
	for _, d := range decls {
		if d.Container == "" {
			types[d.Name] = true
		}
	}
	var top []gosrc.Decl
	for _, d := range decls {
		if d.Container != "" && types[d.Container] {
			members[d.Container] = append(members[d.Container], d)
		} else {
			top = append(top, d)
		}
	}
	ordered := make([]gosrc.Decl, 0, len(decls))
	for _, d := range top {
		ordered = append(ordered, d)
		if d.Container == "" {
			ordered = append(ordered, members[d.Name]...)
		}
	}
	shown := ordered[:min(len(ordered), a.limit)]
	if a.json {
		return a.printJSON(map[string]any{"total": len(ordered), "symbols": a.relDecls(shown)})
	}
	if len(files) == 1 {
		a.printf("%s  package %s\n", a.rel(files[0]), decls[0].Package)
	} else {
		a.printf("package %s  %s\n", decls[0].Package, a.rel(dirOf(files[0])))
	}
	for _, d := range shown {
		indent := ""
		if d.Container != "" && types[d.Container] {
			indent = "  "
		}
		place := fmt.Sprintf("%d-%d", d.StartLine, d.EndLine)
		if len(files) > 1 {
			place = fmt.Sprintf("%s:%d", baseOf(d.File), d.Line)
		}
		a.printf("  %s%s  %s\n", indent, place, clip(d.Signature, 160))
	}
	a.more(len(ordered))
	return nil
}

// packageDirs finds a package by import path, by the end of it, or by name.
func (a *app) packageDirs(arg string) []string {
	var dirs []string
	seen := map[string]bool{}
	for _, file := range a.tree.Files {
		dir := dirOf(file)
		if seen[dir] {
			continue
		}
		seen[dir] = true
		if s := "/" + strings.ReplaceAll(dir, "\\", "/"); strings.HasSuffix(s, "/"+arg) {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) > 0 {
		return dirs
	}
	if dir := gosrc.PackageDir(a.tree.Root, arg); dir != "" {
		return []string{dir}
	}
	return a.tree.ImportedPackages(arg)
}

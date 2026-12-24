package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dave92082/goide/internal/gosrc"
	"github.com/dave92082/goide/internal/lsp"
)

// target is a resolved symbol: where its name is declared. Decl is nil for a
// local variable, a parameter and other names inside a function.
type target struct {
	*gosrc.Decl
	name string
	file string
	line int // one-based
	col  int // zero-based UTF-16
}

func declTarget(d gosrc.Decl) target {
	return target{Decl: &d, name: d.Name, file: d.File, line: d.Line, col: d.Col}
}

func (t target) position() lsp.PositionParams {
	return lsp.PositionParams{
		TextDocument: lsp.TextDocument{URI: lsp.URI(t.file)},
		Position:     lsp.Position{Line: t.line - 1, Character: t.col},
	}
}

func (t target) title() string {
	if t.Decl != nil {
		return t.Qualified()
	}
	return t.name
}

func (t target) isFunc() bool {
	return t.Decl != nil && (t.Kind == "func" || t.Kind == "method" || t.Kind == "interface method")
}

// unique is a query that only d matches.
func unique(d gosrc.Decl) string {
	name := d.Name
	if d.Container != "" {
		name = d.Container + "." + name
	}
	if d.ImportPath == "" {
		return d.Package + "." + name
	}
	return d.ImportPath + "." + name
}

// resolve finds the one declaration that the argument means.
func (a *app) resolve(arg string) (target, error) {
	q, err := gosrc.ParseQuery(arg)
	if err != nil {
		return target{}, usageError{err}
	}
	if q.File != "" {
		if q.File, err = a.existing(q.File); err != nil {
			return target{}, err
		}
	}
	if q.Line > 0 {
		return a.resolvePlace(q)
	}

	found := a.tree.Find(q)
	if len(found) == 0 {
		found = a.tree.FindImported(q)
	}
	if len(found) == 0 && q.File == "" {
		found = a.tree.FindPromoted(q)
	}
	if len(found) == 0 && q.File == "" {
		if found, err = a.searchServer(q); err != nil {
			return target{}, err
		}
	}
	switch len(found) {
	case 0:
		return target{}, a.notFound(q)
	case 1:
		return declTarget(found[0]), nil
	}
	return target{}, a.ambiguous(q, found)
}

func (a *app) existing(path string) (string, error) {
	abs := path
	if !filepath.IsAbs(path) {
		abs = filepath.Join(a.cwd, path)
		if _, err := os.Stat(abs); err != nil {
			abs = filepath.Join(a.tree.Root, path)
		}
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("%s: no such file or directory", path)
	}
	return real, nil
}

func (a *app) resolvePlace(q gosrc.Query) (target, error) {
	f := a.file(q.File)
	if f == nil {
		return target{}, fmt.Errorf("cannot parse %s", q.File)
	}
	line := f.Line(q.Line)
	t := target{file: q.File, line: q.Line}
	switch {
	case q.Ident != "":
		cols := gosrc.IdentCols(line, q.Ident)
		if len(cols) == 0 {
			return target{}, fmt.Errorf("no identifier %q on %s:%d: %s", q.Ident, a.rel(q.File), q.Line, strings.TrimSpace(line))
		}
		t.col = cols[0]
	case q.Col > 0:
		t.col = q.Col - 1
	default:
		for _, d := range f.Decls {
			if d.Line == q.Line {
				return declTarget(d), nil
			}
		}
		return target{}, fmt.Errorf("no declaration starts on %s:%d; name the identifier, as in %s:%d:ident", a.rel(q.File), q.Line, a.rel(q.File), q.Line)
	}
	for _, d := range f.Decls {
		if d.Line == t.line && d.Col <= t.col && t.col < d.Col+len(d.Name) {
			return declTarget(d), nil
		}
	}

	var locs []lsp.Location
	if err := a.call("textDocument/definition", t.position(), &locs); err != nil {
		return target{}, err
	}
	if len(locs) == 0 {
		return target{}, fmt.Errorf("GoLand cannot resolve %s:%d:%d: %s", a.rel(q.File), q.Line, t.col+1, strings.TrimSpace(line))
	}
	return a.targetAt(locs[0]), nil
}

// targetAt describes the declaration at a location.
func (a *app) targetAt(loc lsp.Location) target {
	t := target{file: lsp.Path(loc.URI), line: loc.Range.Start.Line + 1, col: loc.Range.Start.Character}
	f := a.file(t.file)
	if f == nil {
		return t
	}
	t.name = gosrc.IdentAt(f.Line(t.line), t.col)
	for _, d := range f.Decls {
		if d.Line == t.line && d.Col == t.col {
			return declTarget(d)
		}
	}
	return t
}

// searchServer asks GoLand for a name that neither the project nor its direct
// imports declare, such as one in an indirect dependency.
func (a *app) searchServer(q gosrc.Query) ([]gosrc.Decl, error) {
	text := strings.Join(q.Parts[max(0, len(q.Parts)-2):], ".")
	var syms []lsp.Symbol
	if err := a.call("workspace/symbol", map[string]string{"query": text}, &syms); err != nil {
		return nil, err
	}
	var out []gosrc.Decl
	for _, s := range syms {
		t := a.targetAt(s.Location)
		if t.Decl == nil {
			continue
		}
		d := *t.Decl
		d.ImportPath = s.ContainerName
		if q.Match(d) && !d.IsTest() {
			out = append(out, d)
		}
	}
	return gosrc.Pick(out), nil
}

func (a *app) notFound(q gosrc.Query) error {
	msg := fmt.Sprintf("no declaration of %q", q.Text)
	near := gosrc.Pick(a.tree.Search(q.Name()))
	rank(near, q.Name())
	if len(near) > 0 {
		msg += "; similar names:" + a.candidates(near, 8)
	}
	return errors.New(msg)
}

func (a *app) ambiguous(q gosrc.Query, found []gosrc.Decl) error {
	return fmt.Errorf("%q means %s; use one of:%s", q.Text, plural(len(found), "declaration"), a.candidates(found, 15))
}

func (a *app) candidates(decls []gosrc.Decl, limit int) string {
	var b strings.Builder
	for i, d := range decls {
		if i == limit {
			fmt.Fprintf(&b, "\n  ... %d more", len(decls)-limit)
			break
		}
		fmt.Fprintf(&b, "\n  %s  (%s, %s:%d)", unique(d), d.Kind, a.rel(d.File), d.Line)
	}
	return b.String()
}

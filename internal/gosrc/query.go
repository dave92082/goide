package gosrc

import (
	"bytes"
	"fmt"
	"go/ast"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Query is a parsed symbol argument. It names either a symbol (Parts, with an
// optional File) or a place in a file (File and Line).
type Query struct {
	Text  string
	Dir   string   // import path before the last slash, "" when absent
	Parts []string // dot-separated names
	File  string
	Line  int
	Col   int    // one-based, 0 when absent
	Ident string // identifier on Line, "" when absent
}

var (
	placeRE   = regexp.MustCompile(`^(.+\.go):(\d+)(?::(.+))?$`)
	fileRE    = regexp.MustCompile(`^(.+\.go):(.+)$`)
	generic   = regexp.MustCompile(`\[.*\]`)
	versionRE = regexp.MustCompile(`^v\d+$`)
	noise     = strings.NewReplacer("(", "", ")", "", "*", "", "&", "")
)

// ParseQuery accepts Name, Type.Member, pkg.Name, pkg.Type.Member,
// import/path.Name, (*Type).Member, file.go:Name, file.go:LINE,
// file.go:LINE:COL and file.go:LINE:identifier.
func ParseQuery(s string) (Query, error) {
	s = strings.TrimSpace(s)
	q := Query{Text: s}
	if m := placeRE.FindStringSubmatch(s); m != nil {
		q.File = m[1]
		q.Line, _ = strconv.Atoi(m[2])
		if n, err := strconv.Atoi(m[3]); err == nil {
			q.Col = n
		} else {
			q.Ident = m[3]
		}
		return q, nil
	}
	name := s
	if m := fileRE.FindStringSubmatch(s); m != nil {
		q.File, name = m[1], m[2]
	}
	name = generic.ReplaceAllString(noise.Replace(name), "")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		q.Dir, name = name[:i], name[i+1:]
	}
	q.Parts = strings.Split(name, ".")
	for _, p := range q.Parts {
		if p == "" || strings.ContainsAny(p, ": \t") {
			return q, fmt.Errorf("%q is not a symbol; use Name, Type.Member, pkg.Name or file.go:LINE:identifier", s)
		}
	}
	if q.Dir != "" && len(q.Parts) < 2 {
		return q, fmt.Errorf("%q has no symbol name after the package path", s)
	}
	return q, nil
}

// Name is the last part of the query.
func (q Query) Name() string {
	if len(q.Parts) == 0 {
		return q.Ident
	}
	return q.Parts[len(q.Parts)-1]
}

type target struct {
	path  string   // import path
	names []string // Name, or Type and Member
}

// targets lists each way to split a query with a slash into an import path and
// names. A path can contain dots, as in gopkg.in/yaml.v3.Node.
func (q Query) targets() []target {
	var out []target
	for k := 1; q.Dir != "" && k < len(q.Parts); k++ {
		if rest := q.Parts[k:]; len(rest) <= 2 {
			out = append(out, target{q.Dir + "/" + strings.Join(q.Parts[:k], "."), rest})
		}
	}
	return out
}

// Match reports whether d is a declaration that the query can mean.
func (q Query) Match(d Decl) bool {
	if q.Dir == "" {
		return matchNames(q.Parts, d)
	}
	for _, t := range q.targets() {
		if (d.ImportPath == t.path || strings.HasSuffix(d.ImportPath, "/"+t.path)) && matchExact(t.names, d) {
			return true
		}
	}
	return false
}

func matchExact(names []string, d Decl) bool {
	if d.Container == "" {
		return len(names) == 1 && names[0] == d.Name
	}
	return len(names) == 2 && names[0] == d.Container && names[1] == d.Name
}

func matchNames(parts []string, d Decl) bool {
	full := []string{d.Package, d.Name}
	if d.Container != "" {
		full = []string{d.Package, d.Container, d.Name}
	}
	off := len(full) - len(parts)
	if off < 0 {
		return false
	}
	for i, p := range parts {
		isPackage := off+i == 0
		if full[off+i] != p && !(isPackage && path.Base(d.ImportPath) == p) {
			return false
		}
	}
	return true
}

// Find returns the project declarations that the query can mean. A bare name
// prefers package-level declarations over members.
func (t *Tree) Find(q Query) []Decl {
	files := t.Files
	if q.File != "" {
		files = []string{q.File}
	}
	name := []byte(q.Name())
	var all, top []Decl
	for _, f := range Scan(files, func(src []byte) bool { return bytes.Contains(src, name) }) {
		for _, d := range f.Decls {
			if q.Match(d) {
				all = append(all, d)
				if d.Container == "" {
					top = append(top, d)
				}
			}
		}
	}
	if len(q.Parts) == 1 && len(top) > 0 {
		all = top
	}
	return Pick(all)
}

// FindImported looks for the query in the packages that the project imports,
// including the standard library.
func (t *Tree) FindImported(q Query) []Decl {
	if q.File != "" || len(q.Parts) < 2 {
		return nil
	}
	type lookup struct {
		imported
		target
	}
	var lookups []lookup
	for _, tg := range q.targets() {
		lookups = append(lookups, lookup{imported{tg.path, t.importer(tg.path)}, tg})
	}
	if q.Dir == "" && len(q.Parts) <= 3 {
		for _, im := range t.imports(q.Parts[0]) {
			lookups = append(lookups, lookup{im, target{im.path, q.Parts[1:]}})
		}
	}
	var out []Decl
	for _, l := range lookups {
		dir := PackageDir(l.from, l.imported.path)
		if dir == "" {
			continue
		}
		for _, f := range Scan(GoFiles(dir), nil) {
			for _, d := range f.Decls {
				if !d.IsTest() && matchExact(l.names, d) {
					d.ImportPath = l.imported.path
					out = append(out, d)
				}
			}
		}
	}
	return Pick(out)
}

// FindPromoted looks for a member that a type gets from an embedded type, as
// in Type.Member where Type embeds an interface that declares Member.
func (t *Tree) FindPromoted(q Query) []Decl {
	if len(q.Parts) < 2 {
		return nil
	}
	owner := q
	owner.Parts = q.Parts[:len(q.Parts)-1]
	var types []Decl
	if owner.Dir == "" || len(owner.Parts) > 1 {
		if types = t.Find(owner); len(types) == 0 {
			types = t.FindImported(owner)
		}
	}
	var out []Decl
	for _, d := range types {
		if d.Container == "" {
			out = append(out, promoted(d, q.Name(), 5)...)
		}
	}
	return Pick(out)
}

func promoted(owner Decl, member string, depth int) []Decl {
	if depth == 0 || len(owner.embeds) == 0 {
		return nil
	}
	dir := filepath.Dir(owner.File)
	var imports []*ast.ImportSpec
	if f, err := Parse(owner.File); err == nil {
		imports = f.AST.Imports
	}
	var deeper []Decl
	for _, name := range owner.embeds {
		from := dir
		if pkg, typ, ok := strings.Cut(name, "."); ok {
			from, name = importedDir(imports, pkg, dir), typ
		}
		if from == "" {
			continue
		}
		var found, embedded []Decl
		for _, f := range Scan(GoFiles(from), nil) {
			for _, d := range f.Decls {
				if d.Container == name && d.Name == member {
					found = append(found, d)
				} else if d.Container == "" && d.Name == name {
					embedded = append(embedded, d)
				}
			}
		}
		if len(found) > 0 {
			return found
		}
		deeper = append(deeper, embedded...)
	}
	for _, d := range deeper {
		if found := promoted(d, member, depth-1); len(found) > 0 {
			return found
		}
	}
	return nil
}

// importedDir returns the directory of the package that a file calls pkg.
func importedDir(imports []*ast.ImportSpec, pkg, from string) string {
	for _, im := range imports {
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		if im.Name != nil && im.Name.Name == pkg || im.Name == nil && (packageGuess(p) == pkg || path.Base(p) == pkg) {
			return PackageDir(from, p)
		}
	}
	return ""
}

// imported is an import path and a directory whose module resolves it.
type imported struct{ path, from string }

// imports lists the packages that project files can call pkg.
func (t *Tree) imports(pkg string) []imported {
	var out []imported
	seen := map[string]bool{}
	for _, f := range Scan(t.Files, func(src []byte) bool { return bytes.Contains(src, []byte(pkg)) }) {
		for _, im := range f.AST.Imports {
			p, err := strconv.Unquote(im.Path.Value)
			if err != nil || seen[p] {
				continue
			}
			if im.Name != nil && im.Name.Name == pkg || packageGuess(p) == pkg || path.Base(p) == pkg {
				seen[p] = true
				out = append(out, imported{p, filepath.Dir(f.Path)})
			}
		}
	}
	if !seen[pkg] {
		// A standard library package that no file imports yet.
		out = append(out, imported{pkg, t.Root})
	}
	return out
}

// ImportedPackages returns the directories of the packages that project files
// can call pkg, or of the package with this import path.
func (t *Tree) ImportedPackages(pkg string) []string {
	list := []imported{{pkg, t.importer(pkg)}}
	if !strings.Contains(pkg, "/") {
		list = t.imports(pkg)
	}
	var dirs []string
	for _, im := range list {
		if dir := PackageDir(im.from, im.path); dir != "" {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// importer returns the directory of a file that imports the path. A repository
// can have several modules, and only some of them know the path.
func (t *Tree) importer(importPath string) string {
	quoted := []byte(strconv.Quote(importPath))
	for _, f := range Scan(t.Files, func(src []byte) bool { return bytes.Contains(src, quoted) }) {
		return filepath.Dir(f.Path)
	}
	return t.Root
}

// packageGuess is the usual package name of an import path. It skips a major
// version, as in example.com/lib/v2 and gopkg.in/yaml.v3.
func packageGuess(p string) string {
	base := path.Base(p)
	if versionRE.MatchString(base) {
		base = path.Base(path.Dir(p))
	}
	if i := strings.LastIndex(base, ".v"); i > 0 {
		base = base[:i]
	}
	return strings.TrimPrefix(base, "go-")
}

// PackageDir resolves an import path with the go command, or returns "".
func PackageDir(from, importPath string) string {
	if strings.HasPrefix(importPath, "-") {
		return ""
	}
	cmd := exec.Command("go", "list", "-find", "-f", "{{.Dir}}", importPath)
	cmd.Dir = from
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

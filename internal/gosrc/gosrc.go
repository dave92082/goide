// Package gosrc finds Go declarations by name using only the Go parser, so it
// is complete, always reflects the files on disk, and needs no server.
package gosrc

import (
	"bytes"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
)

// Decl is a package-level declaration, a method, a struct field, or an
// interface method.
type Decl struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Container  string `json:"container,omitempty"` // receiver, struct or interface
	Package    string `json:"package"`
	ImportPath string `json:"importPath"`
	File       string `json:"file"`
	Line       int    `json:"line"` // of the name, one-based
	Col        int    `json:"-"`    // of the name, zero-based UTF-16
	StartLine  int    `json:"startLine"`
	EndLine    int    `json:"endLine"`
	DocLine    int    `json:"-"` // first line, including the doc comment
	Signature  string `json:"signature"`

	embeds []string // embedded types, as written: Name or pkg.Name
}

// Qualified is the short name that a query accepts: pkg.Name or pkg.Type.Name.
func (d Decl) Qualified() string {
	if d.Container != "" {
		return d.Package + "." + d.Container + "." + d.Name
	}
	return d.Package + "." + d.Name
}

func (d Decl) IsTest() bool { return strings.HasSuffix(d.File, "_test.go") }

// File is one parsed Go file.
type File struct {
	Path  string
	Lines []string
	AST   *ast.File
	Decls []Decl
	fset  *token.FileSet
}

// Parse parses a file. A file with syntax errors yields what could be parsed.
func Parse(path string) (*File, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(path, src)
}

func parse(path string, src []byte) (*File, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments|parser.SkipObjectResolution)
	if f == nil || f.Name == nil || f.Name.Name == "" {
		return nil, err
	}
	file := &File{Path: path, Lines: strings.Split(string(src), "\n"), AST: f, fset: fset}
	c := collector{File: file, src: src, importPath: importPath(filepath.Dir(path))}
	c.collect()
	return file, nil
}

// Line returns the text of a one-based line.
func (f *File) Line(n int) string {
	if n < 1 || n > len(f.Lines) {
		return ""
	}
	return strings.TrimSuffix(f.Lines[n-1], "\r")
}

// Source returns the lines from start to end, inclusive.
func (f *File) Source(start, end int) string {
	start, end = max(start, 1), min(end, len(f.Lines))
	if start > end {
		return ""
	}
	return strings.Join(f.Lines[start-1:end], "\n")
}

// Enclosing returns the innermost declaration around a line.
func (f *File) Enclosing(line int) (Decl, bool) {
	var best Decl
	found := false
	for _, d := range f.Decls {
		if d.DocLine <= line && line <= d.EndLine && (!found || d.EndLine-d.StartLine < best.EndLine-best.StartLine) {
			best, found = d, true
		}
	}
	return best, found
}

// InComment reports whether a position is inside a comment.
func (f *File) InComment(line, col int) bool {
	tf := f.fset.File(f.AST.Package)
	if tf == nil || line < 1 || line > tf.LineCount() {
		return false
	}
	pos := tf.LineStart(line) + token.Pos(ByteCol(f.Line(line), col))
	for _, g := range f.AST.Comments {
		if g.Pos() <= pos && pos < g.End() {
			return true
		}
	}
	return false
}

// Calls reports whether the code between two positions calls name. A mention
// without a call is a function value, as in http.HandleFunc("/", s.name).
func (f *File) Calls(name string, line, col, endLine, endCol int) bool {
	inside := func(p token.Pos) bool {
		at := f.fset.Position(p)
		c := UTF16Col(f.Line(at.Line), at.Column-1)
		return (at.Line > line || at.Line == line && c >= col) && (at.Line < endLine || at.Line == endLine && c <= endCol)
	}
	found := false
	ast.Inspect(f.AST, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && !found {
			if id := calledName(call.Fun); id != nil && id.Name == name && inside(id.Pos()) {
				found = true
			}
		}
		return !found
	})
	return found
}

func calledName(e ast.Expr) *ast.Ident {
	switch e := e.(type) {
	case *ast.Ident:
		return e
	case *ast.SelectorExpr:
		return e.Sel
	case *ast.ParenExpr:
		return calledName(e.X)
	case *ast.IndexExpr:
		return calledName(e.X)
	case *ast.IndexListExpr:
		return calledName(e.X)
	}
	return nil
}

type collector struct {
	*File
	src        []byte
	importPath string
}

// text is the source between two positions, on one line.
func (c *collector) text(from, to token.Pos) string {
	a, b := c.fset.Position(from).Offset, c.fset.Position(to).Offset
	if a < 0 || b > len(c.src) || a > b {
		return ""
	}
	return strings.Join(strings.Fields(string(c.src[a:b])), " ")
}

func (c *collector) add(id *ast.Ident, kind, container, sig string, node ast.Node, doc *ast.CommentGroup) {
	if id == nil || id.Name == "_" {
		return
	}
	p := c.fset.Position(id.Pos())
	d := Decl{
		Name: id.Name, Kind: kind, Container: container, Package: c.AST.Name.Name, ImportPath: c.importPath,
		File: c.Path, Line: p.Line, Col: UTF16Col(c.Line(p.Line), p.Column-1),
		StartLine: c.fset.Position(node.Pos()).Line, EndLine: c.fset.Position(node.End()).Line, Signature: sig,
	}
	d.DocLine = d.StartLine
	if doc != nil {
		d.DocLine = c.fset.Position(doc.Pos()).Line
	}
	c.Decls = append(c.Decls, d)
}

func (c *collector) collect() {
	for _, decl := range c.AST.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			kind, container := "func", ""
			if decl.Recv != nil && len(decl.Recv.List) > 0 {
				kind, container = "method", baseName(decl.Recv.List[0].Type)
			}
			c.add(decl.Name, kind, container, c.text(decl.Pos(), decl.Type.End()), decl, decl.Doc)
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				var node ast.Node = decl
				doc := decl.Doc
				if decl.Lparen.IsValid() {
					node, doc = spec, nil
				}
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if spec.Doc != nil {
						doc = spec.Doc
					}
					c.addType(spec, node, doc)
				case *ast.ValueSpec:
					if spec.Doc != nil {
						doc = spec.Doc
					}
					sig := decl.Tok.String() + " " + c.text(spec.Pos(), spec.End())
					for _, id := range spec.Names {
						c.add(id, decl.Tok.String(), "", sig, node, doc)
					}
				}
			}
		}
	}
}

func (c *collector) addType(spec *ast.TypeSpec, node ast.Node, doc *ast.CommentGroup) {
	kind, sig := "type", "type "+c.text(spec.Pos(), spec.End())
	memberKind := "field"
	var members *ast.FieldList
	switch t := spec.Type.(type) {
	case *ast.StructType:
		kind, members = "struct", t.Fields
		sig = "type " + c.text(spec.Pos(), t.Pos()) + " struct"
	case *ast.InterfaceType:
		kind, members, memberKind = "interface", t.Methods, "interface method"
		sig = "type " + c.text(spec.Pos(), t.Pos()) + " interface"
	}
	c.add(spec.Name, kind, "", sig, node, doc)
	if members == nil {
		return
	}
	if n := len(c.Decls); n > 0 && c.Decls[n-1].Name == spec.Name.Name {
		for _, field := range members.List {
			if name := typeName(field.Type); len(field.Names) == 0 && name != "" {
				c.Decls[n-1].embeds = append(c.Decls[n-1].embeds, name)
			}
		}
	}
	for _, field := range members.List {
		for _, id := range field.Names {
			c.add(id, memberKind, spec.Name.Name, c.text(field.Pos(), field.End()), field, field.Doc)
		}
	}
}

// baseName is the name of a receiver type.
func baseName(e ast.Expr) string {
	if name := typeName(e); !strings.Contains(name, ".") {
		return name
	}
	return ""
}

// typeName is Name or pkg.Name, without pointers and type arguments.
func typeName(e ast.Expr) string {
	for {
		switch t := e.(type) {
		case *ast.StarExpr:
			e = t.X
		case *ast.ParenExpr:
			e = t.X
		case *ast.IndexExpr:
			e = t.X
		case *ast.IndexListExpr:
			e = t.X
		case *ast.Ident:
			return t.Name
		case *ast.SelectorExpr:
			if pkg, ok := t.X.(*ast.Ident); ok {
				return pkg.Name + "." + t.Sel.Name
			}
			return ""
		default:
			return ""
		}
	}
}

// UTF16Col converts a byte offset in a line to UTF-16 code units.
func UTF16Col(line string, byteCol int) int {
	n := 0
	for _, r := range line[:min(max(byteCol, 0), len(line))] {
		n += max(utf16.RuneLen(r), 1)
	}
	return n
}

// ByteCol converts UTF-16 code units in a line to a byte offset.
func ByteCol(line string, col int) int {
	n := 0
	for i, r := range line {
		if n >= col {
			return i
		}
		n += max(utf16.RuneLen(r), 1)
	}
	return len(line)
}

// IdentAt returns the identifier that starts at a UTF-16 column.
func IdentAt(line string, col int) string {
	rest := line[ByteCol(line, col):]
	if i := strings.IndexFunc(rest, func(r rune) bool { return !isIdent(r) }); i >= 0 {
		return rest[:i]
	}
	return rest
}

// IdentCols returns the UTF-16 columns where name is a whole identifier.
func IdentCols(line, name string) []int {
	var cols []int
	for off := 0; name != ""; {
		i := strings.Index(line[off:], name)
		if i < 0 {
			break
		}
		start := off + i
		off = start + len(name)
		before := strings.TrimRightFunc(line[:start], isIdent)
		if len(before) == start && IdentAt(line[start:], 0) == name {
			cols = append(cols, UTF16Col(line, start))
		}
	}
	return cols
}

func isIdent(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

type module struct{ dir, path string }

var modules sync.Map // directory -> module

// Module returns the directory and the path of the module that owns dir.
func Module(dir string) (string, string) {
	if m, ok := modules.Load(dir); ok {
		return m.(module).dir, m.(module).path
	}
	var m module
	if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
		m.dir = dir
		for _, line := range strings.Split(string(data), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "module" {
				m.path = strings.Trim(f[1], `"`)
				break
			}
		}
	} else if parent := filepath.Dir(dir); parent != dir {
		m.dir, m.path = Module(parent)
	}
	modules.Store(dir, m)
	return m.dir, m.path
}

func importPath(dir string) string {
	mod, path := Module(dir)
	if mod == "" {
		return ""
	}
	rel, err := filepath.Rel(mod, dir)
	switch {
	case err != nil || rel == ".":
		return path
	case path == "std":
		return filepath.ToSlash(rel)
	}
	return path + "/" + filepath.ToSlash(rel)
}

// Tree is a snapshot of the Go files under a project root.
type Tree struct {
	Root    string
	Files   []string
	Changed time.Time // the newest modification of a Go file or a directory
}

// Walk lists the Go files under root, without the directories that the go
// command ignores.
func Walk(root string) (*Tree, error) {
	t := &Tree{Root: root}
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			return nil
		}
		name := e.Name()
		switch {
		case e.IsDir():
			if path != root && (name[0] == '.' || name[0] == '_' || name == "vendor" || name == "node_modules" || name == "testdata") {
				return filepath.SkipDir
			}
		case strings.HasSuffix(name, ".go"):
			t.Files = append(t.Files, path)
		default:
			return nil
		}
		if info, err := e.Info(); err == nil && info.ModTime().After(t.Changed) {
			t.Changed = info.ModTime()
		}
		return nil
	})
	return t, err
}

// Scan parses, in parallel, the files whose content passes keep.
func Scan(files []string, keep func([]byte) bool) []*File {
	out := make([]*File, len(files))
	var wg sync.WaitGroup
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	for i, path := range files {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			src, err := os.ReadFile(path)
			if err != nil || keep != nil && !keep(src) {
				return
			}
			if f, err := parse(path, src); err == nil {
				out[i] = f
			}
		}()
	}
	wg.Wait()
	kept := out[:0]
	for _, f := range out {
		if f != nil {
			kept = append(kept, f)
		}
	}
	return kept
}

// GoFiles lists the Go files directly in dir.
func GoFiles(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	return files
}

// Search returns the declarations whose name contains text, ignoring case.
func (t *Tree) Search(text string) []Decl {
	low := strings.ToLower(text)
	var out []Decl
	for _, f := range Scan(t.Files, func(src []byte) bool { return bytes.Contains(bytes.ToLower(src), []byte(low)) }) {
		for _, d := range f.Decls {
			if strings.Contains(strings.ToLower(d.Name), low) {
				out = append(out, d)
			}
		}
	}
	return out
}

// Pick reduces variants of one symbol, such as files for different operating
// systems, to the one that this host builds. Different symbols are all kept.
func Pick(decls []Decl) []Decl {
	type key struct{ path, pkg, container, name string }
	index := map[key]int{}
	var out []Decl
	for _, d := range decls {
		k := key{d.ImportPath, d.Package, d.Container, d.Name}
		i, seen := index[k]
		if !seen {
			index[k] = len(out)
			out = append(out, d)
		} else if !Builds(out[i].File) && Builds(d.File) {
			out[i] = d
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return !out[i].IsTest() && out[j].IsTest() })
	return out
}

// Builds reports whether the build constraints of a file match this host.
func Builds(file string) bool {
	ok, err := build.Default.MatchFile(filepath.Dir(file), filepath.Base(file))
	return err == nil && ok
}

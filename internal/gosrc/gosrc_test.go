package gosrc

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func project(t *testing.T, files map[string]string) *Tree {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func names(decls []Decl) []string {
	out := []string{}
	for _, d := range decls {
		out = append(out, filepath.Base(d.File)+":"+d.Qualified())
	}
	slices.Sort(out)
	return out
}

func TestFind(t *testing.T) {
	tree := project(t, map[string]string{
		"go.mod":           "module example.com/yaml.v3\n",
		"a/a.go":           "package a\ntype Box[T any] struct{ Size int }\nfunc (b *Box[T]) Get() {}\nfunc Get() {}\ntype Getter interface { Get() }\n",
		"b/a/a.go":         "package a\nfunc Only() {}\nfunc Get() {}\n",
		"named/pkg.go":     "package other\nconst (\n\tOne = 1\n\tTwo = 2\n)\n",
		"os/f_windows.go":  "package os\nfunc F() {}\n",
		"os/f_plan9.go":    "package os\nfunc F() {}\n",
		"os/f_unix.go":     "//go:build !windows && !plan9\n\npackage os\nfunc F() {}\n",
		"vendor/v/v.go":    "package v\nfunc Vendored() {}\n",
		"testdata/junk.go": "package junk\nfunc Junk() {}\n",
	})
	for query, want := range map[string][]string{
		"Box.Get":                      {"a.go:a.Box.Get"},
		"(*Box[int]).Get":              {"a.go:a.Box.Get"},
		"a.Box.Size":                   {"a.go:a.Box.Size"},
		"Get":                          {"a.go:a.Get", "a.go:a.Get"}, // not the methods
		"b/a.Get":                      {"a.go:a.Get"},
		"example.com/yaml.v3/a.Box":    {"a.go:a.Box"},
		"example.com/yaml.v3/a.Getter": {"a.go:a.Getter"},
		"other.Two":                    {"pkg.go:other.Two"},
		"named.Two":                    {"pkg.go:other.Two"},
		"os.F":                         {"f_unix.go:os.F"},
		"Vendored":                     {},
		"Junk":                         {},
		"b.Only":                       {},
	} {
		q, err := ParseQuery(query)
		if err != nil {
			t.Errorf("%s: %v", query, err)
			continue
		}
		if got := names(tree.Find(q)); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", query, got, want)
		}
	}
}

func TestFindImportedAndPromoted(t *testing.T) {
	tree := project(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.24\n",
		"a/a.go": "package a\nimport (\n\tweb \"net/http\"\n\t\"example.com/m/base\"\n)\n" +
			"type Service interface { local; base.Remover }\ntype local interface { Add() }\ntype Client struct { *web.Client }\n",
		"base/base.go": "package base\ntype Remover interface { deep }\ntype deep interface { Remove() }\n",
	})
	for query, want := range map[string]string{
		"web.Client.Do":      "client.go:http.Client.Do",
		"net/http.Client.Do": "client.go:http.Client.Do",
		"strings.Builder":    "builder.go:strings.Builder", // not imported
		"Service.Add":        "a.go:a.local.Add",
		"a.Service.Remove":   "base.go:base.deep.Remove",
		"m/a.Client.Do":      "client.go:http.Client.Do",
	} {
		q, err := ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		got := tree.FindImported(q)
		if len(got) == 0 {
			got = tree.FindPromoted(q)
		}
		if g := names(got); !slices.Equal(g, []string{want}) {
			t.Errorf("%s: got %v, want %s", query, g, want)
		}
	}
}

func TestParseQueryPlaces(t *testing.T) {
	q, err := ParseQuery("dir/f.go:12:name")
	if err != nil || q.File != "dir/f.go" || q.Line != 12 || q.Ident != "name" || q.Col != 0 {
		t.Errorf("identifier: %+v, %v", q, err)
	}
	q, err = ParseQuery("f.go:12:7")
	if err != nil || q.Line != 12 || q.Col != 7 || q.Ident != "" {
		t.Errorf("column: %+v, %v", q, err)
	}
	q, err = ParseQuery("f.go:T.M")
	if err != nil || q.File != "f.go" || q.Line != 0 || !slices.Equal(q.Parts, []string{"T", "M"}) {
		t.Errorf("file: %+v, %v", q, err)
	}
	for _, bad := range []string{"", "a.", "net/http", "f.go:"} {
		if q, err := ParseQuery(bad); err == nil {
			t.Errorf("%q: no error, got %+v", bad, q)
		}
	}
}

func TestIdentColsCountsUTF16(t *testing.T) {
	line := `x := "é😀x"; xx, x := x, "日"`
	// é is a letter and 😀 is not, so the x after 😀 counts as an identifier, but
	// xx does not contain one.
	if got := IdentCols(line, "x"); !slices.Equal(got, []int{0, 9, 17, 22}) {
		t.Errorf("got %v", got)
	}
	for _, col := range IdentCols(line, "x") {
		if IdentAt(line, col) != "x" {
			t.Errorf("column %d does not round-trip", col)
		}
	}
}

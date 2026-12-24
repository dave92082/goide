package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dave92082/goide/internal/gosrc"
	"github.com/dave92082/goide/internal/lsp"
)

func dirOf(path string) string  { return filepath.Dir(path) }
func baseOf(path string) string { return filepath.Base(path) }

func exported(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return unicode.IsUpper(r)
}

// ref is one place in the project, with enough context to understand it.
type ref struct {
	File string `json:"file"`
	Line int    `json:"line"`
	In   string `json:"in,omitempty"` // enclosing declaration
	Text string `json:"text"`
	path string
}

func (a *app) refAt(path string, line int) ref {
	r := ref{File: a.rel(path), Line: line, path: path}
	if f := a.file(path); f != nil {
		r.Text = strings.TrimSpace(f.Line(line))
		if d, ok := f.Enclosing(line); ok {
			r.In = strings.TrimPrefix(d.Qualified(), d.Package+".")
		}
	}
	return r
}

func (a *app) printRefs(refs []ref) {
	file := ""
	for _, r := range refs {
		if r.File != file {
			file = r.File
			a.printf("%s\n", file)
		}
		in := ""
		if r.In != "" {
			in = "  [" + r.In + "]"
		}
		a.printf("  %d%s  %s\n", r.Line, in, clip(r.Text, 160))
	}
}

// references returns the usages of a target in the project, one per line, and
// the number of mentions in comments that it left out.
func (a *app) references(t target) (refs []ref, inComments int, err error) {
	params := t.position()
	params.Context = &lsp.ReferenceContext{}
	var locs []lsp.Location
	for attempt := 0; ; attempt++ {
		locs = nil
		if err := a.call("textDocument/references", params, &locs); err != nil {
			return nil, 0, err
		}
		if attempt == 5 || !a.stale(locs, t.name) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	seen := map[string]bool{}
	for _, l := range locs {
		path, line := lsp.Path(l.URI), l.Range.Start.Line+1
		if !a.inProject(path) || a.noTests && strings.HasSuffix(path, "_test.go") || path == t.file && line == t.line {
			continue
		}
		if f := a.file(path); f != nil && f.InComment(line, l.Range.Start.Character) && !a.comments {
			inComments++
			continue
		}
		if key := fmt.Sprint(path, ":", line); !seen[key] {
			seen[key] = true
			refs = append(refs, a.refAt(path, line))
		}
	}
	sortRefs(refs)
	return refs, inComments, nil
}

func sortRefs(refs []ref) {
	sort.Slice(refs, func(i, j int) bool {
		ti, tj := strings.HasSuffix(refs[i].path, "_test.go"), strings.HasSuffix(refs[j].path, "_test.go")
		switch {
		case ti != tj:
			return tj
		case refs[i].path != refs[j].path:
			return refs[i].path < refs[j].path
		}
		return refs[i].Line < refs[j].Line
	})
}

// stale reports whether the answer is about older content than the disk has:
// then a location does not point at the name.
func (a *app) stale(locs []lsp.Location, name string) bool {
	for _, l := range locs {
		path := lsp.Path(l.URI)
		if !a.inProject(path) || !strings.HasSuffix(path, ".go") {
			continue
		}
		f := a.file(path)
		if f == nil {
			return true
		}
		line := f.Line(l.Range.Start.Line + 1)
		from, to := gosrc.ByteCol(line, l.Range.Start.Character), gosrc.ByteCol(line, l.Range.End.Character)
		if l.Range.Start.Line == l.Range.End.Line && from <= to && line[from:to] != name {
			return true
		}
	}
	return false
}

// interfaceMethods returns the interface methods that a concrete method
// implements. A call through such an interface can run the method.
func (a *app) interfaceMethods(t target) (project, external []target, err error) {
	if t.Decl == nil || t.Kind != "method" {
		return nil, nil, nil
	}
	var locs []lsp.Location
	if err := a.call("textDocument/implementation", t.position(), &locs); err != nil {
		return nil, nil, err
	}
	for _, l := range locs {
		m := a.targetAt(l)
		if m.Decl == nil || m.Kind != "interface method" {
			continue
		}
		if a.inProject(m.file) {
			project = append(project, m)
		} else {
			external = append(external, m)
		}
	}
	return project, external, nil
}

func (a *app) usages(args []string) error {
	t, err := a.resolve(args[0])
	if err != nil {
		return err
	}
	direct, inComments, err := a.references(t)
	if err != nil {
		return err
	}
	ifaces, external, err := a.interfaceMethods(t)
	if err != nil {
		return err
	}
	type group struct {
		Interface string `json:"interface"`
		Usages    []ref  `json:"usages"`
		Total     int    `json:"total"`
	}
	groups := []group{}
	for _, m := range ifaces {
		refs, n, err := a.references(m)
		if err != nil {
			return err
		}
		inComments += n
		groups = append(groups, group{unique(*m.Decl), refs[:min(len(refs), a.limit)], len(refs)})
	}
	var outside []string
	for _, m := range external {
		outside = append(outside, unique(*m.Decl))
	}
	shown := direct[:min(len(direct), a.limit)]
	if a.json {
		if shown == nil {
			shown = []ref{}
		}
		return a.printJSON(map[string]any{
			"symbol": t.title(), "file": a.rel(t.file), "line": t.line, "total": len(direct), "usages": shown,
			"viaInterfaces": groups, "externalInterfaces": outside, "inComments": inComments,
		})
	}

	summary := plural(len(direct), "usage")
	if len(groups) > 0 {
		indirect := 0
		for _, g := range groups {
			indirect += g.Total
		}
		summary = fmt.Sprintf("%s, %d through interfaces", plural(len(direct), "direct usage"), indirect)
	}
	a.printf("%s  %s:%d  %s\n", t.title(), a.rel(t.file), t.line, summary)
	a.printRefs(shown)
	a.more(len(direct))
	for _, g := range groups {
		a.printf("\nvia interface %s  %s; a call there can run this method\n", g.Interface, plural(g.Total, "usage"))
		a.printRefs(g.Usages)
		a.more(g.Total)
	}
	if len(outside) > 0 {
		a.printf("\nalso implements %s; calls from outside the project are not listed\n", strings.Join(outside[:min(len(outside), 5)], ", "))
	}
	if inComments > 0 {
		a.printf("\n%s in comments left out; use --comments\n", plural(inComments, "mention"))
	}
	return nil
}

func (a *app) impls(args []string) error {
	t, err := a.resolve(args[0])
	if err != nil {
		return err
	}
	if t.Decl == nil {
		return fmt.Errorf("%s is not a type or a method", t.title())
	}
	label := "implementation"
	var locs []lsp.Location
	switch t.Kind {
	case "interface", "interface method":
		err = a.call("textDocument/implementation", t.position(), &locs)
	case "method":
		label = "interface method it implements"
		err = a.call("textDocument/implementation", t.position(), &locs)
	case "struct", "type":
		label = "interface it implements"
		var items, supers []lsp.HierarchyItem
		if err = a.call("textDocument/prepareTypeHierarchy", t.position(), &items); err == nil && len(items) > 0 {
			err = a.call("typeHierarchy/supertypes", map[string]any{"item": items[0]}, &supers)
		}
		for _, s := range supers {
			locs = append(locs, lsp.Location{URI: s.URI, Range: s.SelectionRange})
		}
	default:
		return fmt.Errorf("%s is a %s; impls needs a type or a method", t.title(), t.Kind)
	}
	if err != nil {
		return err
	}

	var found []gosrc.Decl
	hidden := 0
	for _, l := range locs {
		m := a.targetAt(l)
		if m.Decl == nil {
			continue
		}
		if !a.lib && !a.inProject(m.file) {
			hidden++
			continue
		}
		found = append(found, *m.Decl)
	}
	sort.SliceStable(found, func(i, j int) bool { return !found[i].IsTest() && found[j].IsTest() })
	shown := found[:min(len(found), a.limit)]
	if a.json {
		return a.printJSON(map[string]any{
			"symbol": t.title(), "relation": label, "total": len(found), "symbols": a.relDecls(shown), "outsideProject": hidden,
		})
	}
	a.printf("%s  %s:%d  %s: %d\n", t.title(), a.rel(t.file), t.line, label, len(found))
	for _, d := range shown {
		a.printf("  %s  %s:%d  %s\n", d.Qualified(), a.rel(d.File), d.Line, clip(d.Signature, 140))
	}
	a.more(len(found))
	if hidden > 0 {
		a.printf("%d outside the project left out; use --lib\n", hidden)
	}
	return nil
}

// caller is a node of the tree of callers.
type caller struct {
	Name      string    `json:"name"`
	File      string    `json:"file"`
	Line      int       `json:"line"` // of the call
	Text      string    `json:"text"`
	Via       string    `json:"via,omitempty"` // interface method of an indirect call
	Callers   []*caller `json:"callers,omitempty"`
	Value     bool      `json:"functionValue,omitempty"` // it mentions the function without a call
	Recursive bool      `json:"seenAbove,omitempty"`
	target    target
}

func (a *app) hierarchyItem(t target) (lsp.HierarchyItem, error) {
	var items []lsp.HierarchyItem
	if err := a.call("textDocument/prepareCallHierarchy", t.position(), &items); err != nil {
		return lsp.HierarchyItem{}, err
	}
	if len(items) == 0 {
		return lsp.HierarchyItem{}, fmt.Errorf("GoLand has no call information for %s", t.title())
	}
	return items[0], nil
}

// callersOf returns the direct callers in the project, also those that call
// through an interface.
func (a *app) callersOf(t target) ([]*caller, error) {
	ifaces, _, err := a.interfaceMethods(t)
	if err != nil {
		return nil, err
	}
	var out []*caller
	// GoLand reports a call through an interface for the concrete method too.
	// The interface goes first, so such a call keeps the name of the interface.
	seen := map[string]bool{}
	for _, callee := range append(ifaces, t) {
		item, err := a.hierarchyItem(callee)
		if err != nil {
			return nil, err
		}
		var calls []lsp.IncomingCall
		if err := a.call("callHierarchy/incomingCalls", map[string]any{"item": item}, &calls); err != nil {
			return nil, err
		}
		for _, c := range calls {
			from := a.targetAt(lsp.Location{URI: c.From.URI, Range: c.From.SelectionRange})
			if from.Decl == nil {
				// A function literal; its callers are those of the function around it.
				if f := a.file(from.file); f != nil {
					if d, ok := f.Enclosing(from.line); ok {
						from = declTarget(d)
					}
				}
			}
			if !a.inProject(from.file) || a.noTests && strings.HasSuffix(from.file, "_test.go") {
				continue
			}
			line, value := from.line, false
			if f := a.file(from.file); f != nil && len(c.FromRanges) > 0 {
				line, value = c.FromRanges[0].Start.Line+1, true
				for _, r := range c.FromRanges {
					if f.Calls(callee.name, r.Start.Line+1, r.Start.Character, r.End.Line+1, r.End.Character) {
						line, value = r.Start.Line+1, false
						break
					}
				}
			}
			if key := fmt.Sprint(from.key(), "@", line); seen[key] {
				continue
			} else {
				seen[key] = true
			}
			n := &caller{Name: from.title(), File: a.rel(from.file), Line: line, Text: a.refAt(from.file, line).Text, Value: value, target: from}
			if callee.file != t.file || callee.line != t.line {
				n.Via = callee.title()
			}
			out = append(out, n)
		}
	}
	return out, nil
}

func (t target) key() string { return fmt.Sprintf("%s:%d:%d", t.file, t.line, t.col) }

func (a *app) callers(args []string) error {
	t, err := a.resolve(args[0])
	if err != nil {
		return err
	}
	if !t.isFunc() {
		return fmt.Errorf("%s is not a function; use: goide usages %s", t.title(), args[0])
	}
	total := 0
	seen := map[string]bool{t.key(): true}
	level := []*caller{{target: t}}
	root := level[0]
	truncated := false
	for depth := 0; depth < max(a.depth, 1) && len(level) > 0; depth++ {
		var next []*caller
		for _, n := range level {
			if total >= a.limit {
				truncated = true
				break
			}
			if n.Callers, err = a.callersOf(n.target); err != nil {
				return err
			}
			for _, c := range n.Callers {
				total++
				if seen[c.target.key()] {
					c.Recursive = true
				} else if c.target.isFunc() {
					next = append(next, c)
				}
				seen[c.target.key()] = true
			}
		}
		level = next
	}
	if a.json {
		if root.Callers == nil {
			root.Callers = []*caller{}
		}
		return a.printJSON(map[string]any{"symbol": t.title(), "callers": root.Callers, "truncated": truncated})
	}
	a.printf("%s  %s:%d  %s\n", t.title(), a.rel(t.file), t.line, plural(len(root.Callers), "direct caller"))
	a.printCallers(root.Callers, "  ")
	if truncated {
		a.printf("... stopped after %d callers; use --limit\n", total)
	}
	return nil
}

func (a *app) printCallers(callers []*caller, indent string) {
	for _, c := range callers {
		note := ""
		if c.Via != "" {
			note += "  (via " + c.Via + ")"
		}
		if c.Value {
			note += "  (function value, not a call)"
		}
		if c.Recursive {
			note += "  (callers shown elsewhere)"
		}
		a.printf("%s%s  %s:%d%s  %s\n", indent, c.Name, c.File, c.Line, note, clip(c.Text, 120))
		a.printCallers(c.Callers, indent+"  ")
	}
}

func (a *app) callees(args []string) error {
	t, err := a.resolve(args[0])
	if err != nil {
		return err
	}
	if !t.isFunc() {
		return fmt.Errorf("%s is not a function", t.title())
	}
	item, err := a.hierarchyItem(t)
	if err != nil {
		return err
	}
	var calls []lsp.OutgoingCall
	if err := a.call("callHierarchy/outgoingCalls", map[string]any{"item": item}, &calls); err != nil {
		return err
	}
	type callee struct {
		Name    string `json:"name"`
		File    string `json:"file"`
		Line    int    `json:"line"`
		Calls   []int  `json:"callLines"`
		Project bool   `json:"inProject"`
	}
	out := []callee{}
	for _, c := range calls {
		to := a.targetAt(lsp.Location{URI: c.To.URI, Range: c.To.SelectionRange})
		n := callee{Name: to.title(), File: a.rel(to.file), Line: to.line, Project: a.inProject(to.file)}
		for _, r := range c.FromRanges {
			n.Calls = append(n.Calls, r.Start.Line+1)
		}
		out = append(out, n)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Project && !out[j].Project })
	shown := out[:min(len(out), a.limit)]
	if a.json {
		return a.printJSON(map[string]any{"symbol": t.title(), "total": len(out), "callees": shown})
	}
	a.printf("%s  %s:%d  %s\n", t.title(), a.rel(t.file), t.line, plural(len(out), "callee"))
	for _, c := range shown {
		a.printf("  %s  %s:%d  (called on line %s)\n", c.Name, c.File, c.Line, strings.Trim(fmt.Sprint(c.Calls), "[]"))
	}
	a.more(len(out))
	return nil
}

// maxVisited bounds the search for tests in a large project.
const maxVisited = 600

func (a *app) tests(args []string) error {
	t, err := a.resolve(args[0])
	if err != nil {
		return err
	}
	level := []target{t}
	if !t.isFunc() {
		if level, err = a.usingFuncs(t); err != nil {
			return err
		}
	}
	type test struct {
		Name     string `json:"name"`
		File     string `json:"file"`
		Line     int    `json:"line"`
		Distance int    `json:"distance"`        // calls between the test and the symbol
		Maybe    bool   `json:"maybe,omitempty"` // reached only through a function value
		target   target
	}
	tests := []*test{}
	type node struct {
		target
		maybe bool
	}
	// The value tells whether every path so far has a function value. A path of
	// real calls replaces such a result.
	seen := map[string]bool{}
	truncated, visited := false, 0
	collect := func(t node, distance int) bool {
		maybe, known := seen[t.key()]
		if known && (!maybe || t.maybe) {
			return false
		}
		seen[t.key()] = t.maybe
		if t.Decl != nil && t.Kind == "func" && t.IsTest() && isTestName(t.name) {
			for _, x := range tests {
				if x.target.key() == t.key() {
					x.Distance, x.Maybe = distance, t.maybe
					return false
				}
			}
			tests = append(tests, &test{t.name, a.rel(t.file), t.line, distance, t.maybe, t.target})
			return false
		}
		return t.isFunc()
	}
	var queue []node
	for _, s := range level {
		if n := (node{target: s}); collect(n, 0) {
			queue = append(queue, n)
		}
	}
	for depth := 1; depth <= a.depth && len(queue) > 0; depth++ {
		if room := maxVisited - visited; len(queue) > room {
			queue, truncated = queue[:room], true
		}
		visited += len(queue)
		found := make([][]*caller, len(queue))
		if err := each(len(queue), func(i int) (err error) {
			if found[i], err = a.callersOf(queue[i].target); err != nil {
				return err
			}
			runners, err := a.suiteRunners(queue[i].target)
			for _, r := range runners {
				found[i] = append(found[i], &caller{target: r})
			}
			return err
		}); err != nil {
			return err
		}
		var next []node
		for i, callers := range found {
			for _, c := range callers {
				if n := (node{c.target, queue[i].maybe || c.Value}); collect(n, depth) {
					next = append(next, n)
				}
			}
		}
		queue = next
	}
	if len(queue) > 0 {
		truncated = true
	}

	byDir := map[string][]string{}
	for _, x := range tests {
		dir := dirOf(x.target.file)
		byDir[dir] = append(byDir[dir], x.Name)
	}
	cmds := []string{}
	for dir, names := range byDir {
		mod, _ := gosrc.Module(dir)
		pkg, _ := filepath.Rel(mod, dir)
		chdir := ""
		if cur, _ := gosrc.Module(a.cwd); cur != mod || a.cwd != mod {
			chdir = "-C " + a.rel(mod) + " "
		}
		sort.Strings(names)
		cmds = append(cmds, fmt.Sprintf("go test %s./%s -run '^(%s)$'", chdir, filepath.ToSlash(pkg), strings.Join(names, "|")))
	}
	sort.Strings(cmds)
	shown := tests[:min(len(tests), a.limit)]
	if a.json {
		return a.printJSON(map[string]any{"symbol": t.title(), "total": len(tests), "tests": shown, "commands": cmds, "truncated": truncated})
	}
	a.printf("%s  %s:%d  %s\n", t.title(), a.rel(t.file), t.line, plural(len(tests), "test"))
	for _, x := range shown {
		note := ""
		if x.Maybe {
			note = "; only through a function value, it may never run"
		}
		a.printf("  %s  %s:%d  (distance %d%s)\n", x.Name, x.File, x.Line, x.Distance, note)
	}
	a.more(len(tests))
	if truncated {
		a.printf("the search stopped early; more tests can reach it (--depth)\n")
	}
	if len(cmds) > 0 {
		a.printf("\nrun:\n")
		for _, c := range cmds {
			a.printf("  %s\n", c)
		}
	}
	return nil
}

// suiteRunners returns the functions that use the type of a test method. A
// testify suite runs such methods by reflection, so they have no callers.
func (a *app) suiteRunners(t target) ([]target, error) {
	if t.Decl == nil || t.Kind != "method" || !t.IsTest() || !isTestName(t.name) {
		return nil, nil
	}
	for _, f := range gosrc.Scan(gosrc.GoFiles(dirOf(t.file)), nil) {
		for _, d := range f.Decls {
			if d.Name == t.Container && d.Container == "" && d.Package == t.Package {
				users, err := a.usingFuncs(declTarget(d))
				return slices.DeleteFunc(users, func(u target) bool { return u.Kind != "func" }), err
			}
		}
	}
	return nil, nil
}

func isTestName(name string) bool {
	for _, p := range []string{"Test", "Benchmark", "Fuzz", "Example"} {
		if rest, ok := strings.CutPrefix(name, p); ok {
			r, _ := utf8.DecodeRuneInString(rest)
			return rest == "" || !unicode.IsLower(r)
		}
	}
	return false
}

// usingFuncs returns the functions that use a type, a variable or a field.
func (a *app) usingFuncs(t target) ([]target, error) {
	refs, _, err := a.references(t)
	if err != nil {
		return nil, err
	}
	var out []target
	for _, r := range refs {
		if f := a.file(r.path); f != nil {
			if d, ok := f.Enclosing(r.Line); ok {
				out = append(out, declTarget(d))
			}
		}
	}
	return out, nil
}

// each runs f for every index with a few workers and joins the errors.
func each(n int, f func(int) error) error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			errs[i] = f(i)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

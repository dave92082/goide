package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dave92082/goide/internal/gosrc"
	"github.com/dave92082/goide/internal/lsp"
)

func jsonDecode(data []byte, v any) error { return json.Unmarshal(data, v) }

// hunk is one changed group of lines.
type hunk struct {
	Line int      `json:"line"`
	Old  []string `json:"old"`
	New  []string `json:"new"`
}

type fileChange struct {
	File  string `json:"file"`
	Hunks []hunk `json:"hunks"`
	path  string
	after string
	mode  os.FileMode
}

// finish shows an edit and writes it when --apply is set. validate can refuse
// the edit or return a warning.
func (a *app) finish(title string, edit lsp.WorkspaceEdit, validate func(map[string][]lsp.TextEdit) (string, error)) error {
	files, err := editsByFile(edit)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("GoLand returned no changes")
	}
	for path := range files {
		if !a.inProject(path) {
			return fmt.Errorf("the change touches %s, which is outside the project; nothing written", path)
		}
	}
	warning := ""
	if validate != nil {
		if warning, err = validate(files); err != nil {
			return err
		}
	}
	changes, total, err := a.plan(files)
	if err != nil {
		return err
	}
	if a.apply {
		if err := write(changes); err != nil {
			return err
		}
	}
	if a.json {
		return a.printJSON(map[string]any{"title": title, "applied": a.apply, "warning": warning, "changes": changes})
	}
	a.printf("%s: %s in %s\n", title, plural(total, "change"), plural(len(changes), "file"))
	left := a.limit
	for _, c := range changes {
		a.printf("%s\n", c.File)
		for _, h := range c.Hunks {
			if left--; left < 0 {
				continue
			}
			for _, l := range h.Old {
				a.printf("  %d - %s\n", h.Line, l)
			}
			for _, l := range h.New {
				a.printf("  %d + %s\n", h.Line, l)
			}
		}
	}
	a.more(total)
	if warning != "" {
		a.printf("warning: %s\n", warning)
	}
	if a.apply {
		a.printf("written; verify with go build ./... and the tests\n")
	} else {
		a.printf("preview only, nothing written; add --apply to write\n")
	}
	return nil
}

func editsByFile(edit lsp.WorkspaceEdit) (map[string][]lsp.TextEdit, error) {
	files := map[string][]lsp.TextEdit{}
	for uri, edits := range edit.Changes {
		files[lsp.Path(uri)] = append(files[lsp.Path(uri)], edits...)
	}
	for _, c := range edit.DocumentChanges {
		if c.Kind != "" {
			return nil, fmt.Errorf("the change needs to %s a file, which goide does not support; nothing written", c.Kind)
		}
		path := lsp.Path(c.TextDocument.URI)
		files[path] = append(files[path], c.Edits...)
	}
	for path, edits := range files {
		if len(edits) == 0 {
			delete(files, path)
		}
	}
	return files, nil
}

// plan computes the new content of each file without writing anything.
func (a *app) plan(files map[string][]lsp.TextEdit) ([]fileChange, int, error) {
	var out []fileChange
	total := 0
	for path, edits := range files {
		info, err := os.Stat(path)
		if err != nil {
			return nil, 0, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, 0, err
		}
		after, hunks, err := applyEdits(string(data), edits)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", a.rel(path), err)
		}
		if len(hunks) == 0 {
			continue
		}
		total += len(hunks)
		out = append(out, fileChange{File: a.rel(path), Hunks: hunks, path: path, after: after, mode: info.Mode().Perm()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, total, nil
}

// applyEdits returns the new text and the changed lines.
func applyEdits(text string, edits []lsp.TextEdit) (string, []hunk, error) {
	starts := []int{0}
	for i := range len(text) {
		if text[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	lineEnd := func(line int) int { // without the newline
		if line+1 < len(starts) {
			return starts[line+1] - 1
		}
		return len(text)
	}
	offset := func(p lsp.Position) (int, error) {
		if p.Line == len(starts) && p.Character == 0 {
			return len(text), nil
		}
		if p.Line < 0 || p.Line >= len(starts) {
			return 0, fmt.Errorf("the edit is on line %d, but the file has %d lines", p.Line+1, len(starts))
		}
		return starts[p.Line] + gosrc.ByteCol(text[starts[p.Line]:lineEnd(p.Line)], p.Character), nil
	}
	type span struct {
		from, to, first, last int // offsets and lines
		text                  string
	}
	var spans []span
	for _, e := range edits {
		from, err := offset(e.Range.Start)
		if err != nil {
			return "", nil, err
		}
		to, err := offset(e.Range.End)
		if err != nil {
			return "", nil, err
		}
		if to < from {
			return "", nil, errors.New("the edit has an inverted range")
		}
		spans = append(spans, span{from, to, e.Range.Start.Line, min(e.Range.End.Line, len(starts)-1), e.NewText})
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].from < spans[j].from })

	var after strings.Builder
	var hunks []hunk
	end := 0
	for i := 0; i < len(spans); {
		first, last := min(spans[i].first, len(starts)-1), spans[i].last
		j := i + 1
		for j < len(spans) && spans[j].first <= last {
			last = max(last, spans[j].last)
			j++
		}
		from, to := starts[first], lineEnd(last)
		after.WriteString(text[end:from])
		var changed strings.Builder
		pos := from
		for _, s := range spans[i:j] {
			if s.from < pos {
				return "", nil, errors.New("the edits overlap")
			}
			changed.WriteString(text[pos:s.from] + s.text)
			pos = s.to
		}
		changed.WriteString(text[pos:to])
		after.WriteString(changed.String())
		end = to
		if h, ok := newHunk(first+1, text[from:to], changed.String()); ok {
			hunks = append(hunks, h)
		}
		i = j
	}
	after.WriteString(text[end:])
	return after.String(), hunks, nil
}

// newHunk drops the lines that are equal on both sides.
func newHunk(line int, before, after string) (hunk, bool) {
	if before == after {
		return hunk{}, false
	}
	o, n := strings.Split(before, "\n"), strings.Split(after, "\n")
	for len(o) > 0 && len(n) > 0 && o[0] == n[0] {
		o, n, line = o[1:], n[1:], line+1
	}
	for len(o) > 0 && len(n) > 0 && o[len(o)-1] == n[len(n)-1] {
		o, n = o[:len(o)-1], n[:len(n)-1]
	}
	return hunk{line, o, n}, true
}

// write puts every new file next to the old one first, so a full disk or a
// permission problem leaves all files unchanged.
func write(changes []fileChange) error {
	temps := make([]string, 0, len(changes))
	defer func() {
		for _, t := range temps {
			_ = os.Remove(t)
		}
	}()
	for _, c := range changes {
		f, err := os.CreateTemp(filepath.Dir(c.path), ".goide-*")
		if err != nil {
			return err
		}
		temps = append(temps, f.Name())
		_, err = f.WriteString(c.after)
		if err = errors.Join(err, f.Chmod(c.mode), f.Close()); err != nil {
			return err
		}
	}
	for i, c := range changes {
		if err := os.Rename(temps[i], c.path); err != nil {
			return fmt.Errorf("%d of %d files written: %w", i, len(changes), err)
		}
	}
	return nil
}

package cli

import (
	"reflect"
	"testing"

	"github.com/dave92082/goide/internal/lsp"
)

func edit(l1, c1, l2, c2 int, text string) lsp.TextEdit {
	return lsp.TextEdit{Range: lsp.Range{Start: lsp.Position{Line: l1, Character: c1}, End: lsp.Position{Line: l2, Character: c2}}, NewText: text}
}

func TestApplyEdits(t *testing.T) {
	for name, tc := range map[string]struct {
		text  string
		edits []lsp.TextEdit
		want  string
		hunks []hunk
	}{
		"two on one line, in any order": {
			"a b a\n", []lsp.TextEdit{edit(0, 4, 0, 5, "long"), edit(0, 0, 0, 1, "long")},
			"long b long\n", []hunk{{1, []string{"a b a"}, []string{"long b long"}}},
		},
		"columns are UTF-16": {
			"\"😀é\" + x\n", []lsp.TextEdit{edit(0, 8, 0, 9, "y")},
			"\"😀é\" + y\n", []hunk{{1, []string{"\"😀é\" + x"}, []string{"\"😀é\" + y"}}},
		},
		"delete whole lines": {
			"a\nb\nc\n", []lsp.TextEdit{edit(1, 0, 2, 0, "")},
			"a\nc\n", []hunk{{2, []string{"b"}, []string{}}},
		},
		"insert at the end of a file without a newline": {
			"a", []lsp.TextEdit{edit(0, 1, 0, 1, "\nb")},
			"a\nb", []hunk{{2, []string{}, []string{"b"}}},
		},
		"keep CRLF": {
			"a\r\nb\r\n", []lsp.TextEdit{edit(1, 0, 1, 1, "x")},
			"a\r\nx\r\n", []hunk{{2, []string{"b\r"}, []string{"x\r"}}},
		},
		"no change": {"a\n", []lsp.TextEdit{edit(0, 0, 0, 1, "a")}, "a\n", nil},
	} {
		got, hunks, err := applyEdits(tc.text, tc.edits)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, tc.want)
		}
		if len(hunks) != len(tc.hunks) || len(hunks) > 0 && !reflect.DeepEqual(hunks, tc.hunks) {
			t.Errorf("%s: hunks %+v, want %+v", name, hunks, tc.hunks)
		}
	}
}

func TestApplyEditsRefusesBadEdits(t *testing.T) {
	for name, edits := range map[string][]lsp.TextEdit{
		"overlap":         {edit(0, 0, 0, 3, "x"), edit(0, 2, 0, 4, "y")},
		"after the end":   {edit(9, 0, 9, 1, "x")},
		"inverted ranges": {edit(0, 3, 0, 1, "x")},
	} {
		if got, _, err := applyEdits("abcdef\n", edits); err == nil {
			t.Errorf("%s: no error, got %q", name, got)
		}
	}
}

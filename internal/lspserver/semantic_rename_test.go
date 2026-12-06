package lspserver

import (
	"fmt"
	"sort"
	"testing"

	"github.com/tliron/glsp/protocol_3_16"
)

// Two unrelated classes share a member name. Through a handle the lexical
// index cannot tell which class "h.x" belongs to (LRM 8.5), but the model can.
var renameWorkspace = map[string]string{
	"file:///p.sv": "package p;\n  class a;\n    int x;\n  endclass\n  class b;\n    int x;\n  endclass\nendpackage\n",
	"file:///m.sv": "module m;\n  import p::*;\n  a ha = new;\n  b hb = new;\n  initial begin\n    ha.x = 1;\n    hb.x = 2;\n  end\nendmodule\n",
}

func renameLines(t *testing.T, s *Server, uri string, line, char int) []string {
	t.Helper()
	edit, err := s.TextDocumentRename(nil, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     protocol.Position{Line: protocol.UInteger(line), Character: protocol.UInteger(char)},
		},
		NewName: "y",
	})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	if edit == nil {
		return out
	}
	for u, edits := range edit.Changes {
		for _, e := range edits {
			out = append(out, fmt.Sprintf("%s:%d", u[len("file:///"):], e.Range.Start.Line))
		}
	}
	sort.Strings(out)
	return out
}

func renameServer(t *testing.T, semantic bool, files map[string]string) *Server {
	t.Helper()
	s := newTestServer()
	s.cfg.SemanticNavigation = &semantic
	for uri, text := range files {
		openText(t, s, uri, text)
	}
	return s
}

// With the flag on, rename follows the model: only a's member and its uses.
func TestSemanticRenameFollowsTheModel(t *testing.T) {
	got := renameLines(t, renameServer(t, true, renameWorkspace), "file:///p.sv", 2, 8)
	want := []string{"m.sv:5", "p.sv:2"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// With the flag off, rename stays lexical: a member select is kept because the
// index does not know the handle's class.
func TestRenameStaysLexicalWithoutTheFlag(t *testing.T) {
	got := renameLines(t, renameServer(t, false, renameWorkspace), "file:///p.sv", 2, 8)
	if len(got) <= 2 {
		t.Errorf("lexical rename should keep both handle uses, got %v", got)
	}
}

// A file that does not parse may be missing names from the model, so rename
// declines the model and uses the lexical search, which keeps every candidate.
func TestSemanticRenameFallsBackWhenAFileDoesNotParse(t *testing.T) {
	files := map[string]string{}
	for k, v := range renameWorkspace {
		files[k] = v
	}
	files["file:///broken.sv"] = "module broken(;\n"
	got := renameLines(t, renameServer(t, true, files), "file:///p.sv", 2, 8)
	if len(got) <= 2 {
		t.Errorf("expected the lexical result, got %v", got)
	}
}

// A call may name an argument (LRM 13.5), which the model does not record, so
// rename adds those sites; a port connection of the same name is not one.
func TestSemanticRenameOfArgumentKeepsCallSites(t *testing.T) {
	files := map[string]string{
		"file:///f.sv": "package fp;\n  function int add(int a, int b);\n    return a + b;\n  endfunction\nendpackage\n",
		"file:///m.sv": "module leaf(input logic a);\nendmodule\nmodule m;\n  import fp::*;\n  logic a;\n  leaf u(.a(a));\n  initial a = add(.a(1), .b(2));\nendmodule\n",
	}
	got := renameLines(t, renameServer(t, true, files), "file:///f.sv", 2, 11)
	want := []string{"f.sv:1", "f.sv:2", "m.sv:6"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A name in a "with" clause is looked up in the object's class first (LRM
// 18.7), so the model's answer for it is not trusted and rename stays lexical.
func TestSemanticRenameDeclinesWhenTheNameIsInAWithClause(t *testing.T) {
	files := map[string]string{
		"file:///c.sv": "class c;\n  rand int x;\nendclass\n",
		"file:///m.sv": "module m;\n  int x;\n  c h = new;\n  initial void'(h.randomize() with { x > 0; });\nendmodule\n",
	}
	got := renameLines(t, renameServer(t, true, files), "file:///c.sv", 1, 11)
	found := false
	for _, l := range got {
		found = found || l == "m.sv:3"
	}
	if !found {
		t.Errorf("the name in the with clause must be renamed too, got %v", got)
	}
}

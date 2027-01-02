package lspserver

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/sv"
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

// renamedText renames the name at the position to "renamed" and returns the
// text of uri with the edits applied as a client would, in UTF-16 columns, and
// the error if the rename was refused. Every edit must replace exactly the word
// under the cursor, whichever search found it, and no other file may change.
func renamedText(t *testing.T, s *Server, uri, text string, line, char int) (string, error) {
	t.Helper()
	edit, err := s.TextDocumentRename(nil, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     protocol.Position{Line: protocol.UInteger(line), Character: protocol.UInteger(char)},
		},
		NewName: "renamed",
	})
	if err != nil && edit != nil {
		t.Errorf("refused with %v, but with edits %v", err, edit.Changes)
	}
	if edit == nil {
		return text, err
	}
	for u, edits := range edit.Changes {
		if u != uri {
			t.Errorf("edits in %s: %v", u, edits)
		}
	}
	word, _, _ := sv.WordAt(text, line, char)
	edits := edit.Changes[uri]
	// Last first, so that an edit does not move the ones still to be applied.
	sort.Slice(edits, func(i, j int) bool {
		a, b := edits[i].Range.Start, edits[j].Range.Start
		return a.Line > b.Line || a.Line == b.Line && a.Character > b.Character
	})
	lines := strings.Split(text, "\n")
	for _, e := range edits {
		if e.Range.Start.Line != e.Range.End.Line {
			t.Fatalf("edit %v spans lines", e.Range)
		}
		units := utf16.Encode([]rune(lines[e.Range.Start.Line]))
		start, end := int(e.Range.Start.Character), int(e.Range.End.Character)
		if start > end || end > len(units) {
			t.Fatalf("edit %v is outside its line", e.Range)
		}
		if got := string(utf16.Decode(units[start:end])); got != word {
			t.Errorf("edit %v replaces %q, want %q", e.Range, got, word)
		}
		lines[e.Range.Start.Line] = string(utf16.Decode(units[:start])) + e.NewText + string(utf16.Decode(units[end:]))
	}
	return strings.Join(lines, "\n"), err
}

// A rename that starts on a macro argument is refused, with and without the
// model, when the macro pastes the argument into a longer name (LRM 22.5.1):
// the design has no name spelled like the argument there.
func TestRenameRefusesAPastedArgument(t *testing.T) {
	const suffix = "`define REG(n) logic n``_q;\n"
	tests := []struct {
		name       string
		text       string
		line, char int
	}{
		{"used nowhere else", suffix + "module t;\n  `REG(foo) logic b;\nendmodule\n", 2, 8},
		{"at the end of a line", suffix + "module t;\n  `REG(foo)\n  logic b;\nendmodule\n", 2, 8},
		{"after non-ASCII text", suffix + "module t;\n  /* \U0001F600 */ `REG(foo) logic b;\nendmodule\n", 2, 18},
		{"also written out", suffix + "module t;\n  `REG(foo) logic b;\n  assign foo_q = 1;\nendmodule\n", 2, 8},
		{"also a symbol", suffix + "module t;\n  logic foo;\n  `REG(foo) logic b;\n  assign foo = 1;\nendmodule\n", 3, 8},
		{"prefix", "`define REG(n) logic r_``n;\nmodule t;\n  `REG(foo) logic b;\n  assign r_foo = 1;\nendmodule\n", 2, 8},
		{"prefix and suffix", "`define REG(n) logic r_``n``_q;\nmodule t;\n  `REG(foo) logic b;\nendmodule\n", 2, 8},
		{"pasted and plain", "`define REG(n) logic n, n``_q;\nmodule t;\n  `REG(foo) logic b;\n  assign foo = 1;\nendmodule\n", 2, 8},
		{"call over several lines", "`define REG(w, n) logic [w-1:0] n``_q;\nmodule t;\n  `REG(\n    4,\n    foo\n  )\nendmodule\n", 4, 5},
	}
	for _, tt := range tests {
		for _, semantic := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, semantic %v", tt.name, semantic), func(t *testing.T) {
				s := renameServer(t, semantic, map[string]string{
					"file:///r.sv":     tt.text,
					"file:///other.sv": "module other;\n  logic foo;\n  assign foo = 1;\nendmodule\n",
				})
				got, err := renamedText(t, s, "file:///r.sv", tt.text, tt.line, tt.char)
				if err == nil {
					t.Fatalf("not refused, got:\n%s", got)
				}
				if want := `cannot rename "foo": the macro REG builds a longer name from it`; err.Error() != want {
					t.Errorf("got error %q, want %q", err, want)
				}
			})
		}
	}
}

// The macro is found where the scan finds it, in an included header.
func TestRenameRefusesAnArgumentPastedByAnIncludedMacro(t *testing.T) {
	dir := t.TempDir()
	writeFileT(t, filepath.Join(dir, "defs.svh"), "`define REG(n) logic n``_q;\n`define PLAIN(n) logic n;\n")
	uri := pathToURI(filepath.Join(dir, "r.sv"))
	const text = "`include \"defs.svh\"\nmodule t;\n  `REG(foo) `PLAIN(bar)\nendmodule\n"
	s := newTestServer()
	s.index.SetIncludeResolverFactory(newBufferedIncludeResolverFactory(nil, newIncludeCache(), nil))
	openText(t, s, uri, text)
	if got, err := renamedText(t, s, uri, text, 2, 8); err == nil {
		t.Errorf("not refused, got:\n%s", got)
	}
	got, err := renamedText(t, s, uri, text, 2, 20)
	if want := strings.Replace(text, "bar", "renamed", 1); err != nil || got != want {
		t.Errorf("got %v:\n%s\nwant:\n%s", err, got, want)
	}
}

// Every other rename beside a paste goes on as before: from an argument that is
// only passed through, and from outside the call. An edit replaces the whole
// word and nothing after it, though the model's range for a pasted name is
// longer than the argument it is placed at.
func TestRenameStillWorksBesideAPaste(t *testing.T) {
	const suffix = "`define REG(n) logic n``_q;\n"
	const plain = "`define REG(n) logic n;\n"
	const both = "`define FF(q, d) logic q``_q; assign q``_q = d;\n"
	tests := []struct {
		name       string
		text       string
		line, char int
		want       string
	}{
		{
			"from the written pasted name",
			suffix + "module t;\n  `REG(foo) logic b;\n  assign foo_q = 1;\nendmodule\n", 3, 10,
			suffix + "module t;\n  `REG(foo) logic b;\n  assign renamed = 1;\nendmodule\n",
		},
		{
			"from a symbol spelled like the argument",
			suffix + "module t;\n  logic foo;\n  `REG(foo) logic b;\n  assign foo = 1;\nendmodule\n", 2, 9,
			suffix + "module t;\n  logic renamed;\n  `REG(foo) logic b;\n  assign renamed = 1;\nendmodule\n",
		},
		{
			"argument passed through, from the argument",
			plain + "module t;\n  `REG(foo) logic b;\n  assign foo = 1;\nendmodule\n", 2, 8,
			plain + "module t;\n  `REG(renamed) logic b;\n  assign renamed = 1;\nendmodule\n",
		},
		{
			"argument passed through, from a use",
			plain + "module t;\n  `REG(foo) logic b;\n  assign foo = 1;\nendmodule\n", 3, 10,
			plain + "module t;\n  `REG(renamed) logic b;\n  assign renamed = 1;\nendmodule\n",
		},
		{
			"plain argument beside a pasted one",
			both + "module t;\n  logic foo;\n  `FF(bar, foo)\nendmodule\n", 3, 12,
			both + "module t;\n  logic renamed;\n  `FF(bar, renamed)\nendmodule\n",
		},
		{
			"unknown macro",
			"module t;\n  logic foo;\n  `NOSUCH(foo)\nendmodule\n", 2, 11,
			"module t;\n  logic renamed;\n  `NOSUCH(renamed)\nendmodule\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := renameServer(t, true, map[string]string{"file:///r.sv": tt.text})
			got, err := renamedText(t, s, "file:///r.sv", tt.text, tt.line, tt.char)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

// The model places a pasted name at its argument, with a range longer than it.
// Rename must not take that range from the model even when asked directly, as
// it is for a macro the server cannot tell pastes.
func TestSemanticRenameLocationsDeclinesALongerRange(t *testing.T) {
	const text = "`define REG(n) logic n``_q;\nmodule t;\n  `REG(foo) logic b;\nendmodule\n"
	s := renameServer(t, true, map[string]string{"file:///r.sv": text})
	if locs, ok := s.semanticRenameLocations("file:///r.sv", protocol.Position{Line: 2, Character: 8}, "foo"); ok {
		t.Errorf("got %v, want it declined", locs)
	}
}

// The check of a range's end must not lose a rename the model can answer. Each
// text names a member of two classes through handles, which only the model
// tells apart, so a decline would show as the other class's member renamed.
func TestSemanticRenameStillAnswersForWrittenNames(t *testing.T) {
	const classes = "class a;\n  int foo;\nendclass\nclass b;\n  int foo;\nendclass\n"
	const renamed = "class a;\n  int renamed;\nendclass\nclass b;\n  int foo;\nendclass\n"
	tests := []struct{ name, before, after string }{
		{
			"ordinary name",
			"module m;\n  a ha = new;\n  b hb = new;\n  initial begin ha.foo = 1; hb.foo = 2; end\nendmodule\n",
			"module m;\n  a ha = new;\n  b hb = new;\n  initial begin ha.renamed = 1; hb.foo = 2; end\nendmodule\n",
		},
		{
			"after non-ASCII text",
			"module m;\n  a ha = new;\n  b hb = new;\n  initial begin /* \u00e9 \U0001F600 */ ha.foo = 1; hb.foo = 2; end\nendmodule\n",
			"module m;\n  a ha = new;\n  b hb = new;\n  initial begin /* \u00e9 \U0001F600 */ ha.renamed = 1; hb.foo = 2; end\nendmodule\n",
		},
		{
			"beside an escaped name",
			"module m;\n  a \\h.a = new;\n  b hb = new;\n  initial begin \\h.a .foo = 1; hb.foo = 2; end\nendmodule\n",
			"module m;\n  a \\h.a = new;\n  b hb = new;\n  initial begin \\h.a .renamed = 1; hb.foo = 2; end\nendmodule\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := classes + tt.before
			s := renameServer(t, true, map[string]string{"file:///r.sv": text})
			got, err := renamedText(t, s, "file:///r.sv", text, 1, 7)
			if want := renamed + tt.after; err != nil || got != want {
				t.Errorf("got %v:\n%s\nwant:\n%s", err, got, want)
			}
		})
	}
}

// An escaped name (LRM 5.6.1) is not renamed, with or without the model, and
// must stay whole.
func TestSemanticRenameLeavesAnEscapedNameAlone(t *testing.T) {
	const text = "module t;\n  logic \\foo ;\n  assign \\foo = 1;\nendmodule\n"
	s := renameServer(t, true, map[string]string{"file:///r.sv": text})
	if got, err := renamedText(t, s, "file:///r.sv", text, 1, 10); err != nil || got != text {
		t.Errorf("got %v:\n%s\nwant it unchanged", err, got)
	}
}

// A later typedef cannot take a package qualifier away from its member.
func TestPackageQualifierBeforeLocalTypedef(t *testing.T) {
	const uri = "file:///m.sv"
	s := renameServer(t, true, map[string]string{uri: `package p;
  typedef int a_t;
endpackage
module m;
  p::a_t v;
  typedef int p;
  p x;
endmodule
module n;
  class p;
    typedef bit a_t;
  endclass
  p::a_t y;
endmodule
`})
	if got := navDefinitionAt(t, s, uri, 4, 2); fmt.Sprint(got) != "[m.sv:0:8]" {
		t.Errorf("definition of qualifier = %v, want package p", got)
	}
	if got := navDefinitionAt(t, s, uri, 4, 5); fmt.Sprint(got) != "[m.sv:1:14]" {
		t.Errorf("definition of member = %v, want a_t", got)
	}
	if got := navDefinitionAt(t, s, uri, 12, 2); fmt.Sprint(got) != "[m.sv:9:8]" {
		t.Errorf("definition of earlier class qualifier = %v, want class p", got)
	}
	refs, err := s.TextDocumentReferences(nil, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     protocol.Position{Line: 0, Character: 8},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].Range.Start != (protocol.Position{Line: 4, Character: 2}) {
		t.Errorf("references to package p = %v, want only the qualifier", refs)
	}
	if got := renameLines(t, s, uri, 4, 2); fmt.Sprint(got) != "[m.sv:0 m.sv:4]" {
		t.Errorf("renaming the qualifier edits %v, want package and qualifier", got)
	}
	if got := renameLines(t, s, uri, 5, 14); fmt.Sprint(got) != "[m.sv:5 m.sv:6]" {
		t.Errorf("renaming the typedef edits %v, want typedef and its use", got)
	}
}

package semantic

import (
	"strings"
	"testing"

	"github.com/jfetkotto/svparse/v2/ast"
	"github.com/jfetkotto/svparse/v2/parser"
	"github.com/jfetkotto/svparse/v2/preprocessor"
)

func serviceForFiles(t *testing.T, files map[string]string) *Service {
	t.Helper()
	var trees []*ast.File
	for uri, text := range files {
		toks, _ := preprocessor.Preprocess(uri, text, nil)
		f, _ := parser.Parse(uri, toks)
		trees = append(trees, f)
	}
	return New(func() Snapshot { return Snapshot{Files: trees, Generation: 1} })
}

// posAt is the position of delta characters into the first occurrence of marker.
func posAt(t *testing.T, text, marker string, delta int) (line, character int) {
	t.Helper()
	idx := strings.Index(text, marker)
	if idx < 0 {
		t.Fatalf("%q not found", marker)
	}
	idx += delta
	return strings.Count(text[:idx], "\n"), idx - (strings.LastIndex(text[:idx], "\n") + 1)
}

func lines(locs []Location) []int {
	var out []int
	for _, l := range locs {
		out = append(out, l.Line)
	}
	return out
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestDefinitionAndReferencesOfASignal(t *testing.T) {
	text := "module m(input a, output b);\n  logic t;\n  assign t = a;\n  assign b = t;\nendmodule\n"
	s := serviceForFiles(t, map[string]string{"u": text})
	l, c := posAt(t, text, "assign b = t", 11)
	def, ok := s.Definition("u", l, c)
	if !ok || len(def) != 1 || def[0].Line != 1 || def[0].Character != 8 {
		t.Fatalf("definition: %+v", def)
	}
	refs, ok := s.References("u", l, c, false)
	if !ok || !equalInts(lines(refs), []int{2, 3}) {
		t.Fatalf("references: %+v", refs)
	}
	refs, _ = s.References("u", l, c, true)
	if !equalInts(lines(refs), []int{1, 2, 3}) {
		t.Fatalf("references with the declaration: %+v", refs)
	}
	// From the declaration itself.
	dl, dc := posAt(t, text, "logic t", 6)
	if refs, _ := s.References("u", dl, dc, false); !equalInts(lines(refs), []int{2, 3}) {
		t.Fatalf("references from the declaration: %+v", refs)
	}
}

// Same spelling, different symbols: a local shadowing a port, and one name in
// two modules.
func TestReferencesTellShadowedNamesApart(t *testing.T) {
	text := "module a(input x, output y);\n  assign y = x;\nendmodule\n" +
		"module b(input x, output y);\n  always_comb begin : blk\n    logic x2;\n    x2 = x;\n  end\n  assign y = x;\nendmodule\n"
	s := serviceForFiles(t, map[string]string{"u": text})
	l, c := posAt(t, text, "assign y = x;", 11) // module a
	refs, _ := s.References("u", l, c, true)
	if !equalInts(lines(refs), []int{0, 1}) {
		t.Fatalf("module a's x: %v", lines(refs))
	}
	l, c = posAt(t, text, "x2 = x", 5) // module b
	refs, _ = s.References("u", l, c, true)
	if !equalInts(lines(refs), []int{3, 6, 8}) {
		t.Fatalf("module b's x: %v", lines(refs))
	}
}

func TestInstantiationNamesResolveToTheInstantiatedModule(t *testing.T) {
	leaf := "module leaf #(parameter W = 1)(input p, output q);\nendmodule\n"
	top := "module top(input a, output b);\n  leaf #(.W(2)) u(.p(a), .q(b));\nendmodule\n"
	s := serviceForFiles(t, map[string]string{"leaf.sv": leaf, "top.sv": top})
	for _, tc := range []struct {
		marker string
		delta  int
		line   int
		char   int
	}{
		{"leaf #", 1, 0, 7}, // the module type
		{".W(2)", 1, 0, 20}, // the parameter name
		{".p(a)", 1, 0, 40}, // the port names
		{".q(b)", 1, 0, 53},
	} {
		l, c := posAt(t, top, tc.marker, tc.delta)
		def, ok := s.Definition("top.sv", l, c)
		if !ok || len(def) != 1 || def[0].URI != "leaf.sv" {
			t.Fatalf("%s: %+v", tc.marker, def)
		}
	}
	l, c := posAt(t, top, "leaf #", 1)
	if def, _ := s.Definition("top.sv", l, c); def[0].Character != 7 {
		t.Fatalf("module name column: %+v", def)
	}
	// Every use of the port p, from its declaration.
	pl, pc := posAt(t, leaf, "input p", 7)
	refs, _ := s.References("leaf.sv", pl, pc, false)
	if len(refs) != 1 || refs[0].URI != "top.sv" {
		t.Fatalf("p's uses: %+v", refs)
	}
}

func TestPackageMembersResolveThroughImportsAndScopes(t *testing.T) {
	pkg := "package p;\n  localparam int K = 2;\n  typedef logic [3:0] nib_t;\n  function int twice(int v); return v * 2; endfunction\nendpackage\n"
	use := "module m;\n  import p::*;\n  nib_t n;\n  int a, b;\n  assign a = K;\n  assign b = p::K + twice(1);\nendmodule\n"
	s := serviceForFiles(t, map[string]string{"p.sv": pkg, "m.sv": use})
	for _, tc := range []struct {
		marker, wantDecl string
		delta, line      int
	}{
		{"assign a = K", "K", 11, 1},
		{"p::K", "K", 3, 1},
		{"twice(1)", "twice", 1, 3},
		{"nib_t n", "nib_t", 1, 2},
	} {
		l, c := posAt(t, use, tc.marker, tc.delta)
		def, ok := s.Definition("m.sv", l, c)
		if !ok || len(def) != 1 || def[0].URI != "p.sv" || def[0].Line != tc.line {
			t.Fatalf("%s: %+v", tc.marker, def)
		}
	}
	// K is used twice in m.sv.
	kl, kc := posAt(t, pkg, "K = 2", 0)
	refs, _ := s.References("p.sv", kl, kc, false)
	if len(refs) != 2 {
		t.Fatalf("K's uses: %+v", refs)
	}
}

func TestNavigationOffNames(t *testing.T) {
	text := "module m;\n  int a;\n  initial $display(a + 1);\nendmodule\n"
	s := serviceForFiles(t, map[string]string{"u": text})
	for _, marker := range []string{"$display", "+ 1", "module m"} {
		l, c := posAt(t, text, marker, 1)
		if def, ok := s.Definition("u", l, c); ok {
			t.Errorf("%s: unexpected definition %+v", marker, def)
		}
	}
}

// TestInterfacePortTypedef resolves the port and the type of "typedef
// port.type_t name;" to the port and the typedef in the port's interface
// (LRM 25.10), not to the typedef being declared.
func TestInterfacePortTypedef(t *testing.T) {
	text := "interface types_if;\n  typedef logic [3:0] id_t;\nendinterface\n" +
		"interface dec_if (types_if types);\n  typedef types.id_t id_t;\nendinterface\n"
	s := serviceForFiles(t, map[string]string{"u": text})
	l, c := posAt(t, text, "types.id_t", len("types."))
	def, ok := s.Definition("u", l, c)
	if !ok || len(def) != 1 || def[0].Line != 1 || def[0].Character != 22 {
		t.Fatalf("type definition: %+v", def)
	}
	l, c = posAt(t, text, "types.id_t", 1)
	def, ok = s.Definition("u", l, c)
	if !ok || len(def) != 1 || def[0].Line != 3 || def[0].Character != 27 {
		t.Fatalf("port definition: %+v", def)
	}
}

// definitionAt is the one declaration Definition finds at line and the UTF-16
// column character of text's file u.
func definitionAt(t *testing.T, s *Service, line, character int) Location {
	t.Helper()
	def, ok := s.Definition("u", line, character)
	if !ok || len(def) != 1 {
		t.Fatalf("definition at %d:%d: %+v", line, character, def)
	}
	return def[0]
}

// TestTypeNameAboveInnerTypedefFindsTheOuter: a typedef is not visible above
// its declaration (LRM 6.18, 26.3), so a type name written above a typedef of
// the same name in its scope names the one further out, and a name below it
// the inner one. The comment before the first use holds characters outside
// the BMP, so its column is counted in UTF-16 units.
func TestTypeNameAboveInnerTypedefFindsTheOuter(t *testing.T) {
	text := "typedef int a_t;\n" +
		"class C;\n" +
		"  /*\U0001D11E\u00e9*/ a_t x;\n" + // a_t at UTF-16 column 10, byte 13
		"  typedef logic [3:0] a_t;\n" +
		"  a_t y;\n" +
		"endclass\n"
	s := serviceForFiles(t, map[string]string{"u": text})
	if d := definitionAt(t, s, 2, 11); d.Line != 0 || d.Character != 12 {
		t.Fatalf("a_t above the inner typedef: %+v, want the outer one at 0:12", d)
	}
	if d := definitionAt(t, s, 4, 3); d.Line != 3 || d.Character != 22 {
		t.Fatalf("a_t below the inner typedef: %+v, want the inner one at 3:22", d)
	}
	refs, ok := s.References("u", 0, 13, false)
	if !ok || len(refs) != 1 || refs[0].Line != 2 || refs[0].Character != 10 || refs[0].EndCharacter != 13 {
		t.Fatalf("uses of the outer a_t: %+v, want only 2:10-13", refs)
	}
	refs, ok = s.References("u", 3, 23, false)
	if !ok || len(refs) != 1 || refs[0].Line != 4 {
		t.Fatalf("uses of the inner a_t: %+v, want only line 4", refs)
	}
}

// TestTypeNameInExpressionAboveInnerTypedef: a type named in an expression,
// as "$bits(a_t)" does, is ordered against the typedefs of its scope too.
func TestTypeNameInExpressionAboveInnerTypedef(t *testing.T) {
	text := "typedef int a_t;\n" +
		"module m;\n" +
		"  localparam int N = $bits(a_t);\n" +
		"  typedef logic [3:0] a_t;\n" +
		"  localparam int M = $bits(a_t);\n" +
		"endmodule\n"
	s := serviceForFiles(t, map[string]string{"u": text})
	l, c := posAt(t, text, "$bits(a_t)", len("$bits(")+1)
	if d := definitionAt(t, s, l, c); d.Line != 0 || d.Character != 12 {
		t.Fatalf("$bits(a_t) above the inner typedef: %+v, want 0:12", d)
	}
	if d := definitionAt(t, s, 4, 28); d.Line != 3 || d.Character != 22 {
		t.Fatalf("$bits(a_t) below the inner typedef: %+v, want 3:22", d)
	}
}

// TestClassScopePrefixAboveInnerClass: the class of "C::t" is looked up as a
// type name is, so above a class of the same name declared in the module it is
// the one in $unit, and the member is that class's.
func TestClassScopePrefixAboveInnerClass(t *testing.T) {
	text := "class C; typedef int t; endclass\n" +
		"module m;\n" +
		"  C::t v;\n" +
		"  localparam int N = $bits(C::t);\n" +
		"  class C; typedef bit t; endclass\n" +
		"  C::t w;\n" +
		"  localparam int M = $bits(C::t);\n" +
		"endmodule\n"
	s := serviceForFiles(t, map[string]string{"u": text})
	for _, tc := range []struct {
		line, char         int
		wantLine, wantChar int
	}{
		{2, 2, 0, 6},   // C above the inner class: the outer one
		{2, 5, 0, 21},  // and its t
		{3, 28, 0, 6},  // the same in an expression
		{3, 31, 0, 21}, //
		{5, 2, 4, 8},   // C below it: the inner one
		{5, 5, 4, 23},  // and its t
		{6, 28, 4, 8},  // the same in an expression
		{6, 31, 4, 23}, //
	} {
		if d := definitionAt(t, s, tc.line, tc.char); d.Line != tc.wantLine || d.Character != tc.wantChar {
			t.Errorf("%d:%d: %+v, want %d:%d", tc.line, tc.char, d, tc.wantLine, tc.wantChar)
		}
	}
}

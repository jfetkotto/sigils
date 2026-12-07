package semantic

import (
	"strings"
	"testing"

	"github.com/jfetkotto/svparse/v2/ast"
	"github.com/jfetkotto/svparse/v2/lint"
	"github.com/jfetkotto/svparse/v2/parser"
	"github.com/jfetkotto/svparse/v2/preprocessor"
)

func serviceFor(t *testing.T, uri, text string) *Service {
	t.Helper()
	toks, _ := preprocessor.Preprocess(uri, text, nil)
	f, _ := parser.Parse(uri, toks)
	return New(func() Snapshot { return Snapshot{Files: []*ast.File{f}, Generation: 1} })
}

// at finds the marker "@" in text, removes it, and describes that position.
func at(t *testing.T, text, word string) (Info, bool) {
	t.Helper()
	i := strings.Index(text, "@")
	if i < 0 {
		t.Fatal("no marker")
	}
	text = text[:i] + text[i+1:]
	line := strings.Count(text[:i], "\n")
	col := i - (strings.LastIndex(text[:i], "\n") + 1)
	return serviceFor(t, "file:///t.sv", text).Describe("file:///t.sv", line, col, word)
}

func TestIdentifierShowsTypeAndWidth(t *testing.T) {
	info, ok := at(t, "module m;\n  logic [7:0] data;\n  logic [7:0] q;\n  assign q = d@ata;\nendmodule\n", "data")
	if !ok || info.Expr == nil {
		t.Fatalf("no info: %+v", info)
	}
	if info.Expr.Text != "data" || info.Expr.Type != "logic [7:0]" || info.Expr.Bits != 8 || info.Expr.Signed {
		t.Fatalf("expr: %+v", info.Expr)
	}
}

func TestOperatorOperandShowsEnclosingResult(t *testing.T) {
	info, ok := at(t, "module m;\n  logic [7:0] a, b;\n  logic [8:0] s;\n  assign s = @a + b;\nendmodule\n", "a")
	if !ok || info.Expr == nil || info.Parent == nil {
		t.Fatalf("no info: %+v", info)
	}
	if info.Expr.Text != "a" || info.Parent.Text != "a + b" || info.Parent.Bits != 8 || info.Parent.ContextBits != 9 {
		t.Fatalf("expr %+v parent %+v", info.Expr, info.Parent)
	}
}

func TestParameterShowsValue(t *testing.T) {
	info, ok := at(t, "module m #(parameter W = 4 * 2);\n  logic [W-1:0] x;\n  assign x = @W;\nendmodule\n", "W")
	if !ok || info.Expr == nil || info.Expr.Value != "8" {
		t.Fatalf("no value: %+v %+v", info.Expr, info.Symbol)
	}
}

func TestConstantExpressionShowsValue(t *testing.T) {
	info, ok := at(t, "module m;\n  localparam int N = 3;\n  logic [7:0] x;\n  assign x = N + @5;\nendmodule\n", "")
	if !ok || info.Expr == nil || info.Expr.Text != "5" {
		t.Fatalf("got %+v", info)
	}
	if info.Parent == nil || info.Parent.Value != "8" {
		t.Fatalf("parent %+v", info.Parent)
	}
}

func TestDeclarationNameShowsType(t *testing.T) {
	info, ok := at(t, "module m;\n  logic signed [3:0] sig@nal;\nendmodule\n", "signal")
	if !ok || info.Symbol == nil || info.Symbol.Type == "" || !info.Symbol.Signed || info.Symbol.Bits != 4 {
		t.Fatalf("got %+v", info.Symbol)
	}
}

func TestNothingToSayAboutKeywords(t *testing.T) {
	if info, ok := at(t, "mod@ule m;\nendmodule\n", "module"); ok {
		t.Fatalf("got %+v", info)
	}
}

func TestMarkdown(t *testing.T) {
	info, _ := at(t, "module m;\n  logic [7:0] a, b;\n  logic [8:0] s;\n  assign s = @a + b;\nendmodule\n", "a")
	md := info.Markdown()
	for _, want := range []string{"`a` : `logic [7:0]` (8 bits)", "in `a + b` : `logic [7:0]` (8 bits, 9 in this assignment)"} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q in %q", want, md)
		}
	}
}

func TestRebuildsWhenGenerationChanges(t *testing.T) {
	toks, _ := preprocessor.Preprocess("u", "module m;\n  logic [3:0] x;\n  assign x = x;\nendmodule\n", nil)
	f1, _ := parser.Parse("u", toks)
	toks, _ = preprocessor.Preprocess("u", "module m;\n  logic [7:0] x;\n  assign x = x;\nendmodule\n", nil)
	f2, _ := parser.Parse("u", toks)
	cur, gen := f1, uint64(1)
	s := New(func() Snapshot { return Snapshot{Files: []*ast.File{cur}, Generation: gen} })
	a, _ := s.Describe("u", 2, 13, "x")
	cur, gen = f2, 2
	b, _ := s.Describe("u", 2, 13, "x")
	if a.Expr == nil || b.Expr == nil || a.Expr.Bits != 4 || b.Expr.Bits != 8 {
		t.Fatalf("a=%+v b=%+v", a.Expr, b.Expr)
	}
}

func TestDiagnosticsGroupedByFile(t *testing.T) {
	s := serviceFor(t, "file:///d.sv", "module m(input a);\n  assign a = 1'b0;\nendmodule\nmodule top;\n  nothere u();\nendmodule\n")
	byFile, gen := s.Diagnostics()
	if gen != 1 {
		t.Fatalf("generation %d", gen)
	}
	codes := map[string]bool{}
	for _, d := range byFile["file:///d.sv"] {
		codes[d.Code] = true
	}
	if !codes["assign-to-input"] || !codes["unknown-module"] || len(byFile) != 1 {
		t.Fatalf("got %+v", byFile)
	}
}

func TestDiagnosticsOfACleanDesignAreEmpty(t *testing.T) {
	s := serviceFor(t, "file:///c.sv", "module leaf(input a, output b);\n  assign b = a;\nendmodule\nmodule top(input x, output y);\n  leaf u(.a(x), .b(y));\nendmodule\n")
	if byFile, _ := s.Diagnostics(); len(byFile) != 0 {
		t.Fatalf("got %+v", byFile)
	}
}

func TestDiagnosticsIncludeUndeclaredNames(t *testing.T) {
	s := serviceFor(t, "file:///u.sv", "module m(output b);\n  assign b = missing;\nendmodule\n")
	byFile, _ := s.Diagnostics()
	ds := byFile["file:///u.sv"]
	if len(ds) != 1 || ds[0].Code != "undeclared-identifier" || ds[0].Range.Line != 1 {
		t.Fatalf("got %+v", byFile)
	}
}

func TestDiagnosticsIncludeArgumentCount(t *testing.T) {
	s := serviceFor(t, "file:///a.sv", "module m;\n  function int add(int a, int b); return a + b; endfunction\n  initial begin int r; r = add(1); r = add(1, 2); end\nendmodule\n")
	byFile, _ := s.Diagnostics()
	ds := byFile["file:///a.sv"]
	if len(ds) != 1 || ds[0].Code != "argument-count" || ds[0].Range.Line != 2 {
		t.Fatalf("got %+v", byFile)
	}
}

const unusedSignal = "module m(input a, output b);\n  logic spare;\n  assign b = a;\nendmodule\n"

func lintCodes(s *Service, uri string) map[string]bool {
	byFile, _ := s.Diagnostics()
	codes := map[string]bool{}
	for _, d := range byFile[uri] {
		codes[d.Code] = true
	}
	return codes
}

func TestDiagnosticsIncludeLintOnlyWhenEnabled(t *testing.T) {
	s := serviceFor(t, "file:///l.sv", unusedSignal)
	if lintCodes(s, "file:///l.sv")["unused-signal"] {
		t.Fatal("lint findings published although lint is off")
	}
	s.SetLint(&lint.Config{})
	if !lintCodes(s, "file:///l.sv")["unused-signal"] {
		t.Fatal("expected unused-signal with lint on")
	}
	s.SetLint(&lint.Config{Rules: map[string]string{"unused-signal": "off"}})
	if lintCodes(s, "file:///l.sv")["unused-signal"] {
		t.Fatal("rule configured off still reported")
	}
	s.SetLint(nil)
	if lintCodes(s, "file:///l.sv")["unused-signal"] {
		t.Fatal("findings kept after lint was turned off")
	}
}

func TestLintHonoursSuppressionComments(t *testing.T) {
	text := "module m(input a, output b);\n  logic spare; // svparse: disable=unused-signal\n  assign b = a;\nendmodule\n"
	toks, _ := preprocessor.Preprocess("file:///s.sv", text, nil)
	f, _ := parser.Parse("file:///s.sv", toks)
	res := preprocessor.PreprocessDetailed("file:///s.sv", text, nil, preprocessor.Options{KeepComments: true})
	s := New(func() Snapshot { return Snapshot{Files: []*ast.File{f}, Directives: res.Comments, Generation: 1} })
	s.SetLint(&lint.Config{})
	if lintCodes(s, "file:///s.sv")["unused-signal"] {
		t.Fatal("the suppression comment was ignored")
	}
}

// Elements of interface arrays connected to interface ports, directly, with
// a modport, by a constant or a genvar, and passed down a level, are clean.
func TestDiagnosticsOfInterfaceArrayElementsAreEmpty(t *testing.T) {
	src := `interface bus_if;
  logic v;
  modport mo (output v);
  modport mi (input v);
endinterface
module leaf (bus_if.mi b);
endmodule
module mid (bus_if.mi b);
  leaf l (.b(b));
endmodule
module top;
  localparam int K = 1;
  bus_if bus [3:0] ();
  bus_if grid [1:0][1:0] ();
  leaf u0 (.b(bus[0]));
  leaf u1 (.b(bus[K]));
  leaf u2 (.b(bus[2].mi));
  leaf u3 (.b(grid[1][0]));
  mid  u4 (.b(bus[3]));
  for (genvar i = 0; i < 4; i++) begin : g
    leaf u (.b(bus[i]));
  end
endmodule
`
	s := serviceFor(t, "file:///ia.sv", src)
	if byFile, _ := s.Diagnostics(); len(byFile) != 0 {
		t.Fatalf("got %+v", byFile)
	}
}

// Interface ports that are arrays of interfaces, connected to a whole array,
// a slice, and passed down a level, with their elements used inside, are
// clean.
func TestDiagnosticsOfInterfaceArrayPortsAreEmpty(t *testing.T) {
	src := `interface bus_if;
  logic v;
  modport mi (input v);
endinterface
module leaf (bus_if.mi b);
endmodule
module many (bus_if.mi b [3:0]);
  leaf l2 (.b(b[2]));
  for (genvar i = 0; i < 4; i++) begin : g
    leaf u (.b(b[i]));
  end
endmodule
module pair (bus_if.mi p [1:0]);
  leaf l (.b(p[0]));
endmodule
module relay (bus_if.mi r [3:0]);
  many m (.b(r));
endmodule
module top;
  bus_if bus [3:0] ();
  bus_if grid [1:0][1:0] ();
  many  u_whole (.b(bus));
  pair  u_slice (.p(grid[1]));
  relay u_relay (.r(bus));
endmodule
`
	s := serviceFor(t, "file:///ap.sv", src)
	if byFile, _ := s.Diagnostics(); len(byFile) != 0 {
		t.Fatalf("got %+v", byFile)
	}
}

// An interface array connected to an instance array, one element to each
// instance, is clean.
func TestDiagnosticsOfInterfaceArraysAcrossInstanceArraysAreEmpty(t *testing.T) {
	src := `interface bus_if;
  logic v;
  modport mi (input v);
endinterface
module leaf (bus_if.mi b);
endmodule
module pair (bus_if.mi p [1:0]);
endmodule
module top;
  bus_if bus [3:0] ();
  bus_if grid [1:0][1:0] ();
  leaf u [3:0] (.b(bus));
  leaf s [1:0] (.b(grid[1]));
  pair w [1:0] (.p(grid));
endmodule
`
	s := serviceFor(t, "file:///ia2.sv", src)
	if byFile, _ := s.Diagnostics(); len(byFile) != 0 {
		t.Fatalf("got %+v", byFile)
	}
}

type mapResolver map[string]string

func (m mapResolver) Resolve(inc, _ string) (string, string, error) {
	return m[inc], "file:///" + inc, nil
}

// TestIncludedFileIsCheckedInItsIncluder checks a header's names against the
// package that includes it (LRM 22.4), not as a file of its own.
func TestIncludedFileIsCheckedInItsIncluder(t *testing.T) {
	const hdr = "typedef struct packed { logic [$bits(tag_e)-1:0] t; } hdr_s;\n"
	parse := func(uri, text string, r preprocessor.IncludeResolver) *ast.File {
		toks, _ := preprocessor.Preprocess(uri, text, r)
		f, _ := parser.Parse(uri, toks)
		return f
	}
	pkg := parse("file:///pkg.sv", "package p;\ntypedef enum logic [1:0] {A, B} tag_e;\n`include \"hdr.svh\"\nendpackage\nmodule top; endmodule\n",
		mapResolver{"hdr.svh": hdr})
	standalone := parse("file:///hdr.svh", hdr, nil)
	run := func(included map[string][]string) map[string][]string {
		s := New(func() Snapshot {
			return Snapshot{Files: []*ast.File{standalone, pkg}, Generation: 1, Included: included}
		})
		byFile, _ := s.Diagnostics()
		out := map[string][]string{}
		for uri, ds := range byFile {
			for _, d := range ds {
				out[uri] = append(out[uri], d.Message)
			}
		}
		return out
	}
	if got := run(nil)["file:///hdr.svh"]; len(got) == 0 {
		t.Fatalf("standalone header should report tag_e as undeclared, got none")
	}
	if got := run(map[string][]string{"file:///hdr.svh": {"file:///pkg.sv"}}); len(got) != 0 {
		t.Fatalf("header checked in its package should be clean, got %v", got)
	}
}

// TestDescribeInIncludedFile answers hover inside a header from its includer's
// tree, with the names that includer has in scope.
func TestDescribeInIncludedFile(t *testing.T) {
	const hdr = "localparam int W = 5;\nlogic [7:0] v;\nassign v = W;\n"
	toks, _ := preprocessor.Preprocess("file:///m.sv", "module m;\n`include \"h.svh\"\nendmodule\n", mapResolver{"h.svh": hdr})
	m, _ := parser.Parse("file:///m.sv", toks)
	htoks, _ := preprocessor.Preprocess("file:///h.svh", hdr, nil)
	h, _ := parser.Parse("file:///h.svh", htoks)
	s := New(func() Snapshot {
		return Snapshot{Files: []*ast.File{h, m}, Generation: 1,
			Included: map[string][]string{"file:///h.svh": {"file:///m.sv"}}}
	})
	info, ok := s.Describe("file:///h.svh", 2, 11, "W")
	if !ok || info.Expr == nil || info.Expr.Text != "W" || info.Expr.Type != "int" {
		t.Fatalf("no info for W: %+v", info)
	}
	if _, ok := s.Describe("file:///h.svh", 9, 0, ""); ok {
		t.Fatal("a position past the header's text should answer nothing")
	}
}

// TestIncludedInTwoContexts checks a header in each includer: a name one
// supplies and the other does not is reported once, and references to a name
// the header declares reach both includers.
func TestIncludedInTwoContexts(t *testing.T) {
	const hdr = "logic hv;\nassign hv = ctx;\n"
	res := mapResolver{"h.svh": hdr}
	parse := func(uri, text string, r preprocessor.IncludeResolver) *ast.File {
		toks, _ := preprocessor.Preprocess(uri, text, r)
		f, _ := parser.Parse(uri, toks)
		return f
	}
	a := parse("file:///a.sv", "module a;\nlogic ctx, o;\n`include \"h.svh\"\nassign o = hv;\nendmodule\n", res)
	b := parse("file:///b.sv", "module b;\nlogic o;\n`include \"h.svh\"\nassign o = hv;\nendmodule\n", res)
	s := New(func() Snapshot {
		return Snapshot{Files: []*ast.File{parse("file:///h.svh", hdr, nil), a, b}, Generation: 1,
			Included: map[string][]string{"file:///h.svh": {"file:///a.sv", "file:///b.sv"}}}
	})
	byFile, _ := s.Diagnostics()
	if got := byFile["file:///h.svh"]; len(got) != 1 || !strings.Contains(got[0].Message, `"ctx"`) {
		t.Fatalf("header diagnostics: %+v", byFile)
	}
	locs, ok := s.References("file:///h.svh", 0, 6, true)
	if !ok || len(locs) != 4 || locs[0].URI != "file:///a.sv" || locs[1].URI != "file:///b.sv" {
		t.Fatalf("references of hv: %v %v", ok, locs)
	}
}

// TestCurrentModelTakesNoSnapshot checks that a request which finds the model
// current does not take a snapshot of the workspace to find out.
func TestCurrentModelTakesNoSnapshot(t *testing.T) {
	toks, _ := preprocessor.Preprocess("file:///t.sv", "module m;\n  logic a;\n  assign a = 1'b0;\nendmodule\n", nil)
	f, _ := parser.Parse("file:///t.sv", toks)
	gen, snaps := uint64(1), 0
	s := New(func() Snapshot { snaps++; return Snapshot{Files: []*ast.File{f}, Generation: gen} })
	s.SetGeneration(func() uint64 { return gen })
	for range 5 {
		s.Describe("file:///t.sv", 2, 9, "a")
	}
	if snaps != 1 {
		t.Fatalf("took %d snapshots for 5 requests of one generation, want 1", snaps)
	}
	gen = 2
	s.Describe("file:///t.sv", 2, 9, "a")
	if snaps != 2 {
		t.Fatalf("took %d snapshots after the workspace changed, want 2", snaps)
	}
}

func TestAssignmentChecksOnlyWhenEnabled(t *testing.T) {
	const uri = "file:///a.sv"
	s := serviceFor(t, uri, "module m; int a [4]; int b [3]; assign a = b; endmodule\n")
	if lintCodes(s, uri)["incompatible-types"] {
		t.Fatal("assignment checked although the option is off")
	}
	s.SetCheckAssignments(true)
	if !lintCodes(s, uri)["incompatible-types"] {
		t.Fatal("expected incompatible-types with the option on")
	}
	s.SetCheckAssignments(false)
	if lintCodes(s, uri)["incompatible-types"] {
		t.Fatal("finding kept after the option was turned off")
	}
}

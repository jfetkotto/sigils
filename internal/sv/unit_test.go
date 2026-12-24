package sv

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// unitWorkspace indexes files, in order, as one compilation unit, resolving
// `include s among them, and counts how often macros go stale.
type unitWorkspace struct {
	ix    *Index
	texts map[string]string
	stale int
}

type mapResolver struct {
	texts map[string]string
	seen  []string
}

func (r *mapResolver) Resolve(path, _ string) (string, string, error) {
	uri := "file:///" + path
	r.seen = append(r.seen, uri)
	return r.texts[uri], uri, nil
}

func (r *mapResolver) Resolved() []string { return r.seen }

func newUnitWorkspace(order []string, texts map[string]string) *unitWorkspace {
	w := &unitWorkspace{ix: NewIndex(), texts: maps.Clone(texts)}
	w.ix.SetIncludeResolverFactory(func() IncludeResolver { return &mapResolver{texts: w.texts} })
	w.ix.OnStaleMacros(func() { w.stale++ })
	var uris []string
	for _, name := range order {
		uris = append(uris, "file:///"+name)
	}
	w.ix.SetUnit(uris, w.read)
	for _, uri := range uris {
		w.ix.SetFile(uri, w.texts[uri])
	}
	return w
}

func (w *unitWorkspace) read(uri string) (string, bool) {
	text, ok := w.texts[uri]
	return text, ok
}

func (w *unitWorkspace) edit(name, text string) (rescanned []string) {
	uri := "file:///" + name
	w.texts[uri] = text
	w.ix.SetFile(uri, text)
	for _, u := range w.ix.PropagateMacros(w.read) {
		w.ix.SetFile(u, w.texts[u])
		rescanned = append(rescanned, strings.TrimPrefix(u, "file:///"))
	}
	return rescanned
}

func (w *unitWorkspace) names(name string) string {
	var out []string
	for _, d := range w.ix.FileDeclarations("file:///" + name) {
		out = append(out, d.Name)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func texts(pairs ...string) map[string]string {
	out := map[string]string{}
	for i := 0; i < len(pairs); i += 2 {
		out["file:///"+pairs[i]] = pairs[i+1]
	}
	return out
}

func (w *unitWorkspace) check(t *testing.T, file, want string) {
	t.Helper()
	if got := w.names(file); got != want {
		t.Errorf("%s declares %q, want %q", file, got, want)
	}
}

const usesDECL = "package pa;\n  `DECL\n  localparam int X = 1;\nendpackage\n"

func TestUnitCarriesMacrosInOrder(t *testing.T) {
	w := newUnitWorkspace([]string{"early.sv", "defs.sv", "pkg.sv", "undef.sv", "late.sv"}, texts(
		"early.sv", "module early;\n`ifdef DECL\n  logic seen;\n`endif\nendmodule\n",
		"defs.sv", "`define DECL localparam int WIDTH = 8;\n",
		"pkg.sv", usesDECL,
		"undef.sv", "`undef DECL\n",
		"late.sv", "module late;\n`ifdef DECL\n  logic seen;\n`endif\nendmodule\n",
	))
	w.check(t, "early.sv", "early")
	w.check(t, "pkg.sv", "WIDTH X pa")
	w.check(t, "late.sv", "late")
	if d := w.ix.Diagnostics("file:///pkg.sv"); len(d) != 0 {
		t.Errorf("pkg.sv: %+v", d)
	}
	if w.stale != 0 {
		t.Errorf("indexing left macros stale %d times", w.stale)
	}
}

func TestUnitFollowsEditsToADefine(t *testing.T) {
	w := newUnitWorkspace([]string{"defs.sv", "other.sv", "mid.sv", "pkg.sv", "last.sv"}, texts(
		"defs.sv", "`define DECL localparam int WIDTH = 8;\n",
		"other.sv", "module other; endmodule\n",
		"mid.sv", "`define MID 1\n",
		"pkg.sv", usesDECL,
		"last.sv", "module last; endmodule\n",
	))
	// Only the file that uses the macro is read again.
	if got := w.edit("defs.sv", "`define DECL localparam int DEPTH = 8;\n"); !slices.Equal(got, []string{"pkg.sv"}) {
		t.Errorf("rescanned %v", got)
	}
	w.check(t, "pkg.sv", "DEPTH X pa")
	// Removing it, and putting it back.
	w.edit("defs.sv", "\n")
	w.check(t, "pkg.sv", "X pa")
	w.edit("defs.sv", "`define DECL localparam int BACK = 8;\n")
	w.check(t, "pkg.sv", "BACK X pa")
	// An edit that leaves the definitions alone disturbs nothing.
	before := w.stale
	if got := w.edit("defs.sv", "`define DECL localparam int BACK = 8;\n// note\n"); got != nil || w.stale != before {
		t.Errorf("a comment: rescanned %v, stale %d", got, w.stale-before)
	}
	// A file between may take the definition away again.
	w.edit("mid.sv", "`define MID 1\n`undef DECL\n")
	w.check(t, "pkg.sv", "X pa")
	w.edit("mid.sv", "`define MID 1\n")
	w.check(t, "pkg.sv", "BACK X pa")
	// A removed file takes its definitions with it.
	w.ix.RemoveFile("file:///defs.sv")
	for _, u := range w.ix.PropagateMacros(w.read) {
		w.ix.SetFile(u, w.texts[u])
	}
	w.check(t, "pkg.sv", "X pa")
}

// A macro made from another is followed through to the file that uses it.
func TestUnitFollowsAChainOfDefines(t *testing.T) {
	w := newUnitWorkspace([]string{"a.sv", "b.sv", "c.sv"}, texts(
		"a.sv", "`define WANT\n",
		"b.sv", "`ifdef WANT\n`define DECL localparam int YES = 1;\n`else\n`define DECL localparam int NO = 1;\n`endif\n",
		"c.sv", usesDECL,
	))
	w.check(t, "c.sv", "X YES pa")
	w.edit("a.sv", "\n")
	w.check(t, "c.sv", "NO X pa")
}

const guarded = "`ifndef H_SVH\n`define H_SVH\npackage pa_h;\n  localparam int OLD = 1;\nendpackage\n`endif\n"

// A guarded header that is both included and listed keeps its declarations,
// and follows its own edits.
func TestUnitGuardedHeaderAlsoListed(t *testing.T) {
	w := newUnitWorkspace([]string{"a.sv", "h.svh", "b.sv"}, texts(
		"a.sv", "`include \"h.svh\"\nmodule a; endmodule\n",
		"h.svh", guarded,
		"b.sv", "`ifdef H_SVH\nmodule b_after; endmodule\n`endif\n",
	))
	w.check(t, "h.svh", "OLD pa_h")
	w.check(t, "b.sv", "b_after")
	w.edit("h.svh", strings.Replace(guarded, "OLD", "RENAMED", 1))
	w.check(t, "h.svh", "RENAMED pa_h")
	w.check(t, "b.sv", "b_after")
}

func TestNoUnitReadsFilesAlone(t *testing.T) {
	w := newUnitWorkspace([]string{"defs.sv", "pkg.sv"}, texts(
		"defs.sv", "`define DECL localparam int WIDTH = 8;\n", "pkg.sv", usesDECL))
	w.ix.SetUnit(nil, nil)
	w.ix.SetFile("file:///pkg.sv", usesDECL)
	w.check(t, "pkg.sv", "X pa")
}

// What another file's macro declares is filed where the macro is used, and the
// defining file keeps its own declarations and errors.
func TestUnitMacroDeclarationsStayWithTheUse(t *testing.T) {
	defs := "`define DECL localparam int WIDTH = 8;\n`define BAD localparam = ;\n`define SIG(n) logic n;\n`define MOD module made; logic inner; endmodule\npackage pa_defs;\n  localparam int OWN = 1;\nendpackage\n"
	use := "module m;\n  `DECL\n  `BAD\n  `SIG(given)\nendmodule\n`MOD\n"
	w := newUnitWorkspace([]string{"defs.sv", "use.sv"}, texts("defs.sv", defs, "use.sv", use))
	w.check(t, "defs.sv", "OWN pa_defs")
	w.check(t, "use.sv", "WIDTH given inner m made")
	if d := w.ix.Diagnostics("file:///defs.sv"); len(d) != 0 {
		t.Errorf("defs.sv: %+v", d)
	}
	d := w.ix.Diagnostics("file:///use.sv")
	if len(d) == 0 || d[0].Line != 2 {
		t.Errorf("use.sv: %+v", d)
	}
	all := w.ix.FileDeclarations("file:///use.sv")
	byName := map[string]Declaration{}
	for _, x := range all {
		byName[x.Name] = x
	}
	for name, want := range map[string]struct {
		line   int
		parent string
	}{"WIDTH": {1, "m"}, "given": {3, "m"}, "made": {5, ""}, "inner": {5, "made"}} {
		x := byName[name]
		parent := ""
		if x.Parent >= 0 && x.Parent < len(all) {
			parent = all[x.Parent].Name
		}
		if x.Line != want.line || parent != want.parent {
			t.Errorf("%s: line %d in %q, want line %d in %q", name, x.Line, parent, want.line, want.parent)
		}
	}
}

// The same for a macro of a header whose guard keeps it from being read again.
func TestUnitMacroOfAGuardedHeader(t *testing.T) {
	hdr := "`ifndef H_SVH\n`define H_SVH\n`define DECL localparam int WIDTH = 8;\npackage pa_h;\nendpackage\n`endif\n"
	w := newUnitWorkspace([]string{"a.sv", "pkg.sv"}, texts(
		"h.svh", hdr,
		"a.sv", "`include \"h.svh\"\nmodule a; endmodule\n",
		"pkg.sv", "`include \"h.svh\"\n"+usesDECL,
	))
	w.check(t, "pkg.sv", "WIDTH X pa")
	w.check(t, "h.svh", "pa_h")
}

// Changes made in several files before they are propagated all arrive, and a
// file that redefines a changed name stops it there.
func TestUnitPropagatesSeveralChanges(t *testing.T) {
	order := []string{"a.sv", "use1.sv", "b.sv", "own.sv", "use2.sv"}
	w := newUnitWorkspace(order, texts(
		"a.sv", "`define DECL localparam int FIRST = 1;\n",
		"use1.sv", usesDECL,
		"b.sv", "`define OTHER one\n",
		"own.sv", "`define DECL localparam int OWN = 1;\n",
		"use2.sv", "module u2;\n  `DECL\n  logic `OTHER;\nendmodule\n",
	))
	w.check(t, "use2.sv", "OWN one u2")
	for name, text := range map[string]string{
		"a.sv": "`define DECL localparam int SECOND = 1;\n",
		"b.sv": "`define OTHER two\n",
	} {
		w.texts["file:///"+name] = text
		w.ix.SetFile("file:///"+name, text)
	}
	var again []string
	for _, u := range w.ix.PropagateMacros(w.read) {
		w.ix.SetFile(u, w.texts[u])
		again = append(again, strings.TrimPrefix(u, "file:///"))
	}
	if !slices.Equal(again, []string{"use1.sv", "use2.sv"}) {
		t.Errorf("rescanned %v", again)
	}
	w.check(t, "use1.sv", "SECOND X pa")
	// own.sv's definition still wins.
	w.check(t, "use2.sv", "OWN two u2")
	w.edit("own.sv", "\n")
	w.check(t, "use2.sv", "SECOND two u2")
}

// A file that clears every definition is a barrier until it stops doing so.
func TestUnitUndefineAll(t *testing.T) {
	w := newUnitWorkspace([]string{"a.sv", "clear.sv", "use.sv"}, texts(
		"a.sv", "`define DECL localparam int FIRST = 1;\n",
		"clear.sv", "`undefineall\n",
		"use.sv", usesDECL,
	))
	w.check(t, "use.sv", "X pa")
	w.edit("clear.sv", "\n")
	w.check(t, "use.sv", "FIRST X pa")
	w.edit("clear.sv", "`undefineall\n")
	w.check(t, "use.sv", "X pa")
}

// A header that only a file of the unit includes, and that uses macros the
// includer defined first, is scanned on its own from what the includer leaves
// (as the server does for every header it finds through `include), not from
// nothing: it must not report the macros as unknown. Covers a header reached
// through another header, and one with an include guard.
func TestUnitHeaderScannedOnItsOwn(t *testing.T) {
	defs := "`ifndef DEFS_SVH\n`define DEFS_SVH\n`define DECL(n) localparam int n = 8;\n`endif\n"
	body := "`ifndef BODY_SVH\n`define BODY_SVH\n`DECL(WIDTH)\nlocalparam int DEPTH = `DECL_W;\n`include \"inner.svh\"\n`endif\n"
	inner := "`DECL(INNER)\n"
	pkg := "`include \"defs.svh\"\n`define DECL_W 4\npackage pa;\n  `include \"body.svh\"\nendpackage\n"
	w := newUnitWorkspace([]string{"pkg.sv"}, texts(
		"defs.svh", defs, "body.svh", body, "inner.svh", inner, "pkg.sv", pkg,
	))
	for _, h := range []string{"defs.svh", "body.svh", "inner.svh"} {
		w.ix.SetFile("file:///"+h, w.texts["file:///"+h])
	}
	for _, f := range []string{"pkg.sv", "body.svh", "inner.svh"} {
		if d := w.ix.Diagnostics("file:///" + f); len(d) != 0 {
			t.Errorf("%s: %+v", f, d)
		}
	}
	w.check(t, "body.svh", "DEPTH WIDTH")
	w.check(t, "inner.svh", "INNER")
}

// A header that only parses where it is included (here, case items inside an
// always block) takes its diagnostics from its includer's scan, never from its
// own: an error in it is reported at the header's line, and a rescan of the
// includer clears it once fixed.
func TestUnitHeaderDiagnosticsComeFromItsIncluder(t *testing.T) {
	items := "2'd0: y = 1'b0;\ndefault: y = 1'b1;\n"
	top := "module m (input logic [1:0] x, output logic y);\n  always_comb begin\n    case (x)\n      `include \"items.svh\"\n    endcase\n  end\nendmodule\n"
	w := newUnitWorkspace([]string{"top.sv"}, texts("items.svh", items, "top.sv", top))
	items_ := "file:///items.svh"
	w.ix.SetFile(items_, items)
	if d := w.ix.Diagnostics(items_); len(d) != 0 {
		t.Errorf("items.svh after its own scan: %+v", d)
	}
	if inc, ok := w.ix.UnitIncluder(items_); !ok || inc != "file:///top.sv" {
		t.Errorf("UnitIncluder = %q, %v", inc, ok)
	}
	if _, ok := w.ix.UnitIncluder("file:///top.sv"); ok {
		t.Error("a file of the unit has no includer")
	}

	broken := "2'd0: y = ;\ndefault: y = 1'b1;\n"
	w.texts[items_] = broken
	w.ix.SetFile(items_, broken)
	if d := w.ix.Diagnostics(items_); len(d) != 0 {
		t.Errorf("items.svh's own scan reported %+v", d)
	}
	w.ix.SetFile("file:///top.sv", top)
	if d := w.ix.Diagnostics(items_); len(d) == 0 || d[0].Line != 0 {
		t.Errorf("items.svh after its includer's scan: %+v", d)
	}
	if d := w.ix.Diagnostics("file:///top.sv"); len(d) != 0 {
		t.Errorf("top.sv: %+v", d)
	}

	w.texts[items_] = items
	w.ix.SetFile(items_, items)
	w.ix.SetFile("file:///top.sv", top)
	if d := w.ix.Diagnostics(items_); len(d) != 0 {
		t.Errorf("items.svh once fixed: %+v", d)
	}
}

// A removed file that defined a macro just as an earlier file had does not
// bring it back when the earlier definition goes.
func TestUnitRemovedFileLeavesNoMacro(t *testing.T) {
	w := newUnitWorkspace([]string{"a.sv", "b.sv", "c.sv"}, texts(
		"x.svh", "`define X 1\n",
		"a.sv", "`include \"x.svh\"\n",
		"b.sv", "`include \"x.svh\"\n",
		"c.sv", "`ifdef X\nmodule with_x;\nendmodule\n`else\nmodule without_x;\nendmodule\n`endif\n",
	))
	w.check(t, "c.sv", "with_x")
	delete(w.texts, "file:///b.sv")
	w.ix.RemoveFile("file:///b.sv")
	w.edit("a.sv", "// nothing\n")
	w.check(t, "c.sv", "without_x")
}

// Removing the first file of the unit leaves the workspace's own macros to the
// files after it, also past one that uses nothing the file defined.
func TestUnitRemovedFirstFileKeepsInitialMacros(t *testing.T) {
	w := &unitWorkspace{ix: NewIndex(), texts: texts(
		"a.sv", "`define X\n",
		"b.sv", "module b;\nendmodule\n",
		"c.sv", "`ifdef X\n`endif\n`ifdef GIVEN\nmodule given;\nendmodule\n`else\nmodule not_given;\nendmodule\n`endif\n",
	)}
	w.ix.SetInitialMacros(map[string]string{"GIVEN": ""})
	uris := []string{"file:///a.sv", "file:///b.sv", "file:///c.sv"}
	w.ix.SetUnit(uris, w.read)
	for _, uri := range uris {
		w.ix.SetFile(uri, w.texts[uri])
	}
	w.check(t, "c.sv", "given")
	delete(w.texts, "file:///a.sv")
	w.ix.RemoveFile("file:///a.sv")
	for _, uri := range w.ix.PropagateMacros(w.read) {
		w.ix.SetFile(uri, w.texts[uri])
	}
	w.check(t, "c.sv", "given")
}

// A first file that is missing when the unit is set up and comes to undefine
// one of the workspace's macros takes it from the files after it.
func TestUnitFirstFileArrivesLate(t *testing.T) {
	w := &unitWorkspace{ix: NewIndex(), texts: texts(
		"b.sv", "`ifdef GIVEN\nmodule given;\nendmodule\n`else\nmodule not_given;\nendmodule\n`endif\n",
	)}
	w.ix.SetInitialMacros(map[string]string{"GIVEN": ""})
	w.ix.SetUnit([]string{"file:///a.sv", "file:///b.sv"}, w.read)
	w.ix.SetFile("file:///b.sv", w.texts["file:///b.sv"])
	w.check(t, "b.sv", "given")
	w.edit("a.sv", "`undef GIVEN\n")
	w.check(t, "b.sv", "not_given")
}

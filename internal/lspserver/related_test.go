package lspserver

import (
	"testing"

	"github.com/jfetkotto/svparse/v2/ast"
	"github.com/jfetkotto/svparse/v2/diag"
)

// A finding svparse reports at a macro use carries the place in the `define
// it was expanded from, which the client gets as related information.
func TestRelatedInformationReachesClient(t *testing.T) {
	const use, def = "file:///w/top.sv", "file:///w/defs.svh"
	shown := semanticDiagnostics([]diag.Diagnostic{{
		Code: "case-type", Severity: diag.Hint, Message: "case item differs",
		Range: ast.Position{File: use, Line: 4, Character: 2, EndLine: 4, EndCharacter: 7},
		Related: []diag.Related{
			{Range: ast.Position{File: def, Line: 9, Character: 4, EndLine: 9, EndCharacter: 8}, Message: "expanded from macro `PICK"},
			{Range: ast.Position{File: "untitled:1", Line: 1}, Message: "not a file"},
		},
	}})
	got := diagnosticsToProtocol(shown)
	if len(got) != 1 || len(got[0].RelatedInformation) != 1 {
		t.Fatalf("got %+v", got)
	}
	r := got[0].RelatedInformation[0]
	if r.Location.URI != def || r.Location.Range.Start.Line != 9 || r.Location.Range.End.Character != 8 || r.Message != "expanded from macro `PICK" {
		t.Errorf("related %+v", r)
	}
}

// A change in the related places alone is a change to publish.
func TestSameDiagnosticsComparesRelated(t *testing.T) {
	a := []shownDiagnostic{{Line: 1, Message: "m", Related: []shownRelated{{URI: "file:///a.svh", Line: 2}}}}
	b := []shownDiagnostic{{Line: 1, Message: "m", Related: []shownRelated{{URI: "file:///a.svh", Line: 3}}}}
	c := []shownDiagnostic{{Line: 1, Message: "m", Related: []shownRelated{{URI: "file:///a.svh", Line: 2}}}}
	if sameDiagnostics(a, b) {
		t.Error("different related places compared equal")
	}
	if !sameDiagnostics(a, c) {
		t.Error("equal lists compared different")
	}
	if !sameDiagnostics(nil, []shownDiagnostic{}) {
		t.Error("nil and empty compared different")
	}
}

// Through the whole pass: a lint finding in a macro body is published where
// the macro is used, pointing at the `define.
func TestMacroFindingIsShownAtItsUse(t *testing.T) {
	h := newSemanticHarness(t)
	h.s.sem.SetLint(h.s.lintConfig(h.s.cfg))
	const uri = "file:///m.sv"
	h.set(t, uri, "`define SPARE logic spare;\nmodule m(input a, output b);\n  `SPARE\n  assign b = a;\nendmodule\n")
	var found bool
	for _, d := range h.diagnostics(uri) {
		if d.Code == nil || d.Code.Value != "unused-signal" {
			continue
		}
		found = true
		if d.Range.Start.Line != 2 || d.Range.Start.Character != 2 {
			t.Errorf("at %+v, want the use on line 3", d.Range)
		}
		if len(d.RelatedInformation) != 1 || d.RelatedInformation[0].Location.URI != uri || d.RelatedInformation[0].Location.Range.Start.Line != 0 {
			t.Errorf("related %+v, want the `define on line 1", d.RelatedInformation)
		}
	}
	if !found {
		t.Fatalf("no unused-signal finding: %+v", h.diagnostics(uri))
	}
}

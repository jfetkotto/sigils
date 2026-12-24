package sv

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestIndexLookup(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\nendmodule\n")

	locs, ok := ix.Lookup("top")
	if !ok || len(locs) != 1 {
		t.Fatalf("Lookup(top) = %+v, %v", locs, ok)
	}
	if locs[0].URI != "file:///a.sv" || locs[0].Line != 0 || locs[0].Character != 7 {
		t.Fatalf("unexpected location: %+v", locs[0])
	}
	if len(ix.files) != 1 {
		t.Fatalf("indexed %d files, want 1", len(ix.files))
	}
}

func TestIndexLookupMissing(t *testing.T) {
	ix := NewIndex()
	if _, ok := ix.Lookup("nope"); ok {
		t.Fatalf("expected no result for an unindexed name")
	}
}

func TestIndexSetFileReplacesPriorEntries(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module old_name;\nendmodule\n")
	ix.SetFile("file:///a.sv", "module new_name;\nendmodule\n")

	if _, ok := ix.Lookup("old_name"); ok {
		t.Fatalf("expected old_name to be gone after rescanning the same URI")
	}
	if locs, ok := ix.Lookup("new_name"); !ok || len(locs) != 1 {
		t.Fatalf("Lookup(new_name) = %+v, %v", locs, ok)
	}
}

func TestIndexMultipleFilesSameName(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module dup;\nendmodule\n")
	ix.SetFile("file:///b.sv", "module dup;\nendmodule\n")

	locs, ok := ix.Lookup("dup")
	if !ok || len(locs) != 2 {
		t.Fatalf("Lookup(dup) = %+v, %v; want 2 locations", locs, ok)
	}
}

func TestIndexRemoveFile(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\nendmodule\n")
	ix.RemoveFile("file:///a.sv")

	if _, ok := ix.Lookup("top"); ok {
		t.Fatalf("expected top to be gone after RemoveFile")
	}
	if len(ix.files) != 0 {
		t.Fatalf("indexed %d files, want 0", len(ix.files))
	}
}

func TestIndexRemoveFileOnlyAffectsThatFile(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module shared;\nendmodule\n")
	ix.SetFile("file:///b.sv", "module shared;\nendmodule\n")
	ix.RemoveFile("file:///a.sv")

	locs, ok := ix.Lookup("shared")
	if !ok || len(locs) != 1 || locs[0].URI != "file:///b.sv" {
		t.Fatalf("Lookup(shared) = %+v, %v; want only file:///b.sv", locs, ok)
	}
}

func TestIndexLookupReturnsIndependentCopy(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\nendmodule\n")

	locs, _ := ix.Lookup("top")
	locs[0].URI = "mutated"

	fresh, _ := ix.Lookup("top")
	if fresh[0].URI != "file:///a.sv" {
		t.Fatalf("Lookup should return an independent copy, got mutated state: %+v", fresh[0])
	}
}

func TestParamsExcludesLocalParams(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf #(parameter int WIDTH = 8, localparam int FIXED = 1) ();\nendmodule\n")

	params, ok := ix.Params("leaf")
	if !ok || len(params) != 1 || params[0].Name != "WIDTH" {
		t.Fatalf("Params(leaf) = %+v, %v", params, ok)
	}
}

func TestFindInstantiationPortAlsoResolvesParameterOverrides(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf #(parameter int WIDTH = 8) ();\nendmodule\n")

	locs, ok := ix.FindInstantiationPort("leaf", "WIDTH")
	if !ok || len(locs) != 1 || locs[0].Kind != KindParameter {
		t.Fatalf("FindInstantiationPort(leaf, WIDTH) = %+v, %v", locs, ok)
	}

	decl, ok := ix.InstantiationPortInfo("leaf", "WIDTH")
	if !ok || decl.Kind != KindParameter || decl.Detail != "int" || decl.Default() != "8" {
		t.Fatalf("InstantiationPortInfo(leaf, WIDTH) = %+v, %v", decl, ok)
	}
}

func TestScopedOccurrencesForInstantiationConnectionExcludesUnrelatedModule(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf(input logic clk);\nendmodule\n")
	ix.SetFile("file:///leaf2.sv", "module leaf2(input logic clk);\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n  leaf u_leaf(.clk(a));\n  leaf2 u_leaf2(.clk(b));\nendmodule\n")

	locs := ix.ScopedOccurrencesForInstantiationConnection("leaf", "clk")

	foundLeafDecl, foundLeafConn, foundLeaf2Conn := false, false, false
	for _, l := range locs {
		switch {
		case l.URI == "file:///leaf.sv":
			foundLeafDecl = true
		case l.URI == "file:///top.sv" && l.Line == 1:
			foundLeafConn = true
		case l.URI == "file:///top.sv" && l.Line == 2:
			foundLeaf2Conn = true
		}
	}
	if !foundLeafDecl {
		t.Fatalf("expected leaf's own clk declaration in results, got %+v", locs)
	}
	if !foundLeafConn {
		t.Fatalf("expected u_leaf's .clk( connection in results, got %+v", locs)
	}
	if foundLeaf2Conn {
		t.Fatalf("expected u_leaf2's .clk( connection (a different, unrelated module) to be excluded, got %+v", locs)
	}
}

func TestScopedOccurrencesForInstantiationConnectionFindsAllInstantiationsOfSameModule(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf(input logic clk);\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n  leaf u_a(.clk(a));\n  leaf u_b(.clk(b));\nendmodule\n")

	locs := ix.ScopedOccurrencesForInstantiationConnection("leaf", "clk")

	foundA, foundB := false, false
	for _, l := range locs {
		if l.URI != "file:///top.sv" {
			continue
		}
		if l.Line == 1 {
			foundA = true
		}
		if l.Line == 2 {
			foundB = true
		}
	}
	if !foundA || !foundB {
		t.Fatalf("expected both u_a's and u_b's .clk( connections in results, got %+v", locs)
	}
}

func TestScopedOccurrencesForInstantiationConnectionParamOverride(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf #(parameter int WIDTH = 8) ();\nendmodule\n")
	ix.SetFile("file:///leaf2.sv", "module leaf2 #(parameter int WIDTH = 4) ();\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n  leaf #(.WIDTH(16)) u_a();\n  leaf2 #(.WIDTH(2)) u_b();\nendmodule\n")

	locs := ix.ScopedOccurrencesForInstantiationConnection("leaf", "WIDTH")

	foundLeafOverride, foundLeaf2Override := false, false
	for _, l := range locs {
		if l.URI != "file:///top.sv" {
			continue
		}
		if l.Line == 1 {
			foundLeafOverride = true
		}
		if l.Line == 2 {
			foundLeaf2Override = true
		}
	}
	if !foundLeafOverride {
		t.Fatalf("expected leaf's .WIDTH( override in results, got %+v", locs)
	}
	if foundLeaf2Override {
		t.Fatalf("expected leaf2's unrelated .WIDTH( override to be excluded, got %+v", locs)
	}
}

func TestScopedOccurrencesForInstantiationConnectionIncludesLocalOccurrences(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf(input logic clk);\n  always_ff @(posedge clk) begin end\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n  leaf u_leaf(.clk(a));\nendmodule\n")

	locs := ix.ScopedOccurrencesForInstantiationConnection("leaf", "clk")

	foundDecl, foundBodyRef := false, false
	for _, l := range locs {
		if l.URI != "file:///leaf.sv" {
			continue
		}
		if l.Line == 0 {
			foundDecl = true
		}
		if l.Line == 1 {
			foundBodyRef = true
		}
	}
	if !foundDecl || !foundBodyRef {
		t.Fatalf("expected both clk's own declaration and its in-body always_ff reference, got %+v", locs)
	}
}

func TestFindInstantiationPortResolvesToTargetModulePort(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf(input logic clk, output logic [7:0] data);\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n  leaf u_leaf(.clk(sig));\nendmodule\n")

	locs, ok := ix.FindInstantiationPort("leaf", "clk")
	if !ok || len(locs) != 1 {
		t.Fatalf("FindInstantiationPort(leaf, clk) = %+v, %v", locs, ok)
	}
	if locs[0].URI != "file:///leaf.sv" || locs[0].Kind != KindPort {
		t.Fatalf("unexpected location: %+v", locs[0])
	}
}

func TestFindInstantiationPortNoMatchForUnknownPort(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf(input logic clk);\nendmodule\n")

	if _, ok := ix.FindInstantiationPort("leaf", "not_a_port"); ok {
		t.Fatalf("expected no match for a port leaf doesn't have")
	}
}

func TestInstantiationPortInfoReturnsDetail(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf(input logic clk, output logic [7:0] data);\nendmodule\n")

	decl, ok := ix.InstantiationPortInfo("leaf", "data")
	if !ok || decl.Kind != KindPort || decl.Detail != "output logic [7:0]" {
		t.Fatalf("InstantiationPortInfo(leaf, data) = %+v, %v", decl, ok)
	}
}

func TestFindDefinitionQualifiedLookup(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pkg;
  function void helper();
  endfunction
endpackage
`)

	// Position doesn't matter for a qualified lookup -- resolved purely by
	// qualifier + name, searched globally.
	locs, ok := ix.FindDefinition("file:///anywhere.sv", 0, 0, "helper", "pkg", true)
	if !ok || len(locs) != 1 {
		t.Fatalf("FindDefinition(pkg::helper) = %+v, %v", locs, ok)
	}
	if locs[0].URI != "file:///pkg.sv" || locs[0].Line != 1 {
		t.Fatalf("unexpected location: %+v", locs[0])
	}
}

func TestFindDefinitionQualifiedLookupThroughEnumTypedef(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pa_pkg;
  typedef enum int {
    S_FOO,
    S_BAR,
    S_BAZ
  } en_States;
endpackage
`)

	// "pa_pkg::en_States::S_BAZ" -- QualifierAt only ever returns the
	// identifier immediately before the final "::" ("en_States"), so the
	// leading "pa_pkg::" never reaches this lookup at all; this is exactly
	// what the LSP layer passes through for that reference (position is
	// irrelevant to a qualified lookup, so a dummy one is used here, same
	// as TestFindDefinitionQualifiedLookup above).
	locs, ok := ix.FindDefinition("file:///anywhere.sv", 0, 0, "S_BAZ", "en_States", true)
	if !ok || len(locs) != 1 {
		t.Fatalf("FindDefinition(en_States::S_BAZ) = %+v, %v", locs, ok)
	}
	if locs[0].URI != "file:///pkg.sv" {
		t.Fatalf("unexpected location: %+v", locs[0])
	}
}

func TestFindDefinitionQualifiedLookupThroughEnumTypedefOnlyMatchesEnumMembers(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pa_pkg;
  localparam int S_BAZ = 5;
  typedef enum int { S_FOO } en_States;
endpackage
`)

	// en_States doesn't actually declare S_BAZ -- it's an unrelated
	// sibling localparam in the same package -- so this must not resolve,
	// even though a naive "search the typedef's enclosing scope for any
	// same-named sibling" would otherwise find it.
	if _, ok := ix.FindDefinition("file:///anywhere.sv", 0, 0, "S_BAZ", "en_States", true); ok {
		t.Fatalf("expected no match: S_BAZ is not a member of en_States")
	}
}

func TestFindDefinitionQualifiedLookupIgnoresNonContainerQualifier(t *testing.T) {
	ix := NewIndex()
	// "helper" exists, but "not_a_pkg" isn't a class or package, so
	// "not_a_pkg::helper" must not resolve through it.
	ix.SetFile("file:///a.sv", `module not_a_pkg;
  function void helper();
  endfunction
endmodule
`)
	if _, ok := ix.FindDefinition("file:///a.sv", 0, 0, "helper", "not_a_pkg", true); ok {
		t.Fatalf("expected no match: a module is not a valid :: qualifier container")
	}
}

func TestFindDefinitionScopeChainPrefersLocalOverGlobal(t *testing.T) {
	ix := NewIndex()
	classA := `class A;
  function void helper();
  endfunction
endclass
`
	classB := `class B;
  function void helper();
  endfunction
endclass
`
	ix.SetFile("file:///a.sv", classA)
	ix.SetFile("file:///b.sv", classB)

	// From inside class A's body (line 1, inside the function's own
	// header even -- position 0,0 is inside "class A" itself, so use a
	// position on line 1 which is inside class A's span), an unqualified
	// "helper" should resolve to A's helper, not B's, and not both.
	locs, ok := ix.FindDefinition("file:///a.sv", 1, 2, "helper", "", false)
	if !ok || len(locs) != 1 {
		t.Fatalf("FindDefinition(helper) = %+v, %v; want exactly one local match", locs, ok)
	}
	if locs[0].URI != "file:///a.sv" {
		t.Fatalf("expected the local (class A) helper, got %+v", locs[0])
	}
}

func TestFindDefinitionUnqualifiedFunctionDoesNotFallBackAcrossFiles(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///util.sv", "function void util();\nendfunction\n")
	ix.SetFile("file:///main.sv", "module top;\nendmodule\n")

	// "util" is a bare, file-scope function in a different file -- with no
	// qualifier and no local declaration in scope, it must not resolve
	// via the global fallback (functions aren't globally referenceable by
	// bare name without a package/class qualifier or module-local
	// visibility).
	if _, ok := ix.FindDefinition("file:///main.sv", 0, 0, "util", "", false); ok {
		t.Fatalf("expected no cross-file fallback match for a bare function reference")
	}
}

func TestFindDefinitionUnqualifiedModuleFallsBackAcrossFiles(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf;\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n  leaf u_leaf();\nendmodule\n")

	locs, ok := ix.FindDefinition("file:///top.sv", 1, 3, "leaf", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///leaf.sv" {
		t.Fatalf("FindDefinition(leaf) = %+v, %v", locs, ok)
	}
}

func TestFindDefinitionResolvesModuleInstanceNameFromUsageSite(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module leaf;\nendmodule\n\nmodule top;\n  leaf u_leaf();\n  logic x;\n  assign x = u_leaf.y;\nendmodule\n")

	// Line 4 ("  leaf u_leaf();") is where the instance itself is declared;
	// line 6 ("  assign x = u_leaf.y;") is a later usage site with no
	// declaration of its own -- it must resolve back to the instance's
	// name in the instantiation statement.
	locs, ok := ix.FindDefinition("file:///a.sv", 6, 15, "u_leaf", "", false)
	if !ok || len(locs) != 1 {
		t.Fatalf("FindDefinition(u_leaf) = %+v, %v; want exactly one match", locs, ok)
	}
	if locs[0].Line != 4 || locs[0].Kind != KindVariable {
		t.Fatalf("expected u_leaf's declaration at line 4 (KindVariable), got %+v", locs[0])
	}
}

func TestFindDefinitionResolvesInterfaceInstanceNameFromUsageSite(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "interface leaf_if ();\n  logic [3:0] ck;\nendinterface\n\nmodule top;\n  leaf_if #(.WIDTH(4)) u_leaf ();\n  logic x;\n  assign x = u_leaf.ck[0];\nendmodule\n")

	locs, ok := ix.FindDefinition("file:///a.sv", 7, 13, "u_leaf", "", false)
	if !ok || len(locs) != 1 {
		t.Fatalf("FindDefinition(u_leaf) = %+v, %v; want exactly one match", locs, ok)
	}
	if locs[0].Line != 5 || locs[0].Kind != KindVariable {
		t.Fatalf("expected u_leaf's declaration at line 5 (KindVariable), got %+v", locs[0])
	}
}

func TestFindDefinitionWalksUpMultipleScopeLevels(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pkg;
  typedef logic [7:0] byte_t;

  class inner;
    function byte_t get();
    endfunction
  endclass
endpackage
`)

	// Position inside "function byte_t get();" (line 4) -- byte_t isn't
	// declared in the function or the class, only up at the package
	// level, so this only resolves if the scope chain actually walks
	// past the class to the package.
	locs, ok := ix.FindDefinition("file:///pkg.sv", 4, 15, "byte_t", "", false)
	if !ok || len(locs) != 1 {
		t.Fatalf("FindDefinition(byte_t) = %+v, %v", locs, ok)
	}
	if locs[0].Line != 1 {
		t.Fatalf("expected byte_t's declaration at line 1, got %+v", locs[0])
	}
}

func TestFindDeclarationPrefersPrototypeOverBody(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", `class foo;
  extern function void bar();
endclass
function foo::bar();
endfunction
`)

	decl, ok := ix.FindDeclaration("file:///a.sv", 1, 2, "bar", "", false)
	if !ok || len(decl) != 1 {
		t.Fatalf("FindDeclaration = %+v, %v", decl, ok)
	}
	if decl[0].Line != 1 || !decl[0].Prototype {
		t.Fatalf("expected the prototype at line 1, got %+v", decl[0])
	}
}

func TestFindDefinitionPrefersBodyOverPrototype(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", `class foo;
  extern function void bar();
endclass
function foo::bar();
endfunction
`)

	def, ok := ix.FindDefinition("file:///a.sv", 1, 2, "bar", "", false)
	if !ok || len(def) != 1 {
		t.Fatalf("FindDefinition = %+v, %v", def, ok)
	}
	if def[0].Line != 3 || def[0].Prototype {
		t.Fatalf("expected the out-of-line body at line 3, got %+v", def[0])
	}
}

func TestFindDeclarationSameAsDefinitionWhenNoPrototypeExists(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\n  function void helper();\n  endfunction\nendmodule\n")

	decl, ok1 := ix.FindDeclaration("file:///a.sv", 1, 3, "helper", "", false)
	def, ok2 := ix.FindDefinition("file:///a.sv", 1, 3, "helper", "", false)
	if !ok1 || !ok2 {
		t.Fatalf("expected both to resolve: decl ok=%v def ok=%v", ok1, ok2)
	}
	if len(decl) != 1 || len(def) != 1 || decl[0] != def[0] {
		t.Fatalf("expected identical results when there's no prototype anywhere, got decl=%+v def=%+v", decl, def)
	}
}

func TestFindDeclarationModuleSameAsDefinition(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf;\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n  leaf u_leaf();\nendmodule\n")

	decl, ok1 := ix.FindDeclaration("file:///top.sv", 1, 3, "leaf", "", false)
	def, ok2 := ix.FindDefinition("file:///top.sv", 1, 3, "leaf", "", false)
	if !ok1 || !ok2 || len(decl) != 1 || len(def) != 1 || decl[0] != def[0] {
		t.Fatalf("expected identical module results, got decl=%+v (%v) def=%+v (%v)", decl, ok1, def, ok2)
	}
}

func TestIndexPorts(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf(input logic clk, input logic rst_n);\nendmodule\n")

	ports, ok := ix.Ports("leaf")
	if !ok || len(ports) != 2 || ports[0].Name != "clk" || ports[1].Name != "rst_n" {
		t.Fatalf("Ports(leaf) = %+v, %v", ports, ok)
	}
}

func TestIndexPortsMissing(t *testing.T) {
	ix := NewIndex()
	if _, ok := ix.Ports("nope"); ok {
		t.Fatalf("expected no ports for an unknown name")
	}
}

func TestIndexPortsIgnoresNonContainerKind(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "typedef logic [7:0] leaf;\n")
	if _, ok := ix.Ports("leaf"); ok {
		t.Fatalf("expected Ports to ignore a typedef sharing a module's name")
	}
}

func TestIndexStructFields(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "typedef struct packed { logic [7:0] a; logic b; } bus_t;\n")

	fields, ok := ix.StructFields("bus_t")
	if !ok || len(fields) != 2 || fields[0].Name != "a" || fields[1].Name != "b" {
		t.Fatalf("StructFields(bus_t) = %+v, %v", fields, ok)
	}
}

func TestIndexStructFieldsMissing(t *testing.T) {
	ix := NewIndex()
	if _, ok := ix.StructFields("nope"); ok {
		t.Fatalf("expected no fields for an unknown name")
	}
}

func TestIndexStructFieldsIgnoresNonStructTypedef(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "typedef logic [7:0] bus_t;\n")
	if _, ok := ix.StructFields("bus_t"); ok {
		t.Fatalf("expected StructFields to ignore a plain alias typedef")
	}
}

func TestIndexStructFieldsAcceptsUnion(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "typedef union packed { logic [7:0] a; logic [7:0] b; } u_t;\n")
	if _, ok := ix.StructFields("u_t"); !ok {
		t.Fatalf("expected StructFields to accept a union typedef")
	}
}

func TestIndexInterfaceMembers(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "interface in_bus;\n  logic [31:0] hAddr;\n  logic hWrite;\n  modport mo_master (output hAddr, output hWrite);\nendinterface\n")

	members, ok := ix.InterfaceMembers("in_bus")
	if !ok || len(members) != 2 || members[0].Name != "hAddr" || members[1].Name != "hWrite" {
		t.Fatalf("InterfaceMembers(in_bus) = %+v, %v", members, ok)
	}
	if members[0].Detail != "logic [31:0]" {
		t.Fatalf("expected hAddr's detail to be its declared type, got %q", members[0].Detail)
	}
}

func TestIndexInterfaceMembersMissing(t *testing.T) {
	ix := NewIndex()
	if _, ok := ix.InterfaceMembers("nope"); ok {
		t.Fatalf("expected no members for an unknown name")
	}
}

func TestIndexInterfaceMembersIgnoresNonInterfaceKind(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module in_bus;\n  logic hAddr;\nendmodule\n")
	if _, ok := ix.InterfaceMembers("in_bus"); ok {
		t.Fatalf("expected InterfaceMembers to ignore a module sharing an interface's name")
	}
}

func TestIndexInterfaceMembersExcludesModports(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "interface in_bus;\n  logic hAddr;\n  modport mo_master (output hAddr);\nendinterface\n")

	members, ok := ix.InterfaceMembers("in_bus")
	if !ok || len(members) != 1 || members[0].Name != "hAddr" {
		t.Fatalf("expected only the signal member, got %+v, %v", members, ok)
	}
}

func TestIndexFindInterfaceMember(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "interface in_bus;\n  logic [31:0] hAddr;\nendinterface\n")

	locs, ok := ix.FindInterfaceMember("in_bus", "hAddr")
	if !ok || len(locs) != 1 || locs[0].Line != 1 {
		t.Fatalf("FindInterfaceMember(in_bus, hAddr) = %+v, %v", locs, ok)
	}
}

func TestIndexFindInterfaceMemberMissing(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "interface in_bus;\n  logic hAddr;\nendinterface\n")
	if _, ok := ix.FindInterfaceMember("in_bus", "nope"); ok {
		t.Fatalf("expected no location for an unknown member name")
	}
}

func TestIndexInterfaceMemberInfo(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "interface in_bus;\n  logic [31:0] hAddr;\nendinterface\n")

	d, ok := ix.InterfaceMemberInfo("in_bus", "hAddr")
	if !ok || d.Kind != KindVariable || d.Detail != "logic [31:0]" {
		t.Fatalf("InterfaceMemberInfo(in_bus, hAddr) = %+v, %v", d, ok)
	}
}

func TestIndexTypedefReturnsFullDeclaration(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "typedef struct packed { logic [7:0] a; } bus_t;\n")

	d, ok := ix.Typedef("bus_t")
	if !ok || d.Kind != KindTypedef || d.TypedefKind() != "struct" || len(d.Fields()) != 1 {
		t.Fatalf("Typedef(bus_t) = %+v, %v", d, ok)
	}
}

func TestIndexTypedefMissing(t *testing.T) {
	ix := NewIndex()
	if _, ok := ix.Typedef("nope"); ok {
		t.Fatalf("expected no typedef for an unknown name")
	}
}

func TestIndexTypedefAcceptsAliasAndEnum(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "typedef logic [7:0] byte_t;\ntypedef enum {IDLE} state_t;\n")

	if _, ok := ix.Typedef("byte_t"); !ok {
		t.Fatalf("expected Typedef to accept a plain alias typedef")
	}
	if _, ok := ix.Typedef("state_t"); !ok {
		t.Fatalf("expected Typedef to accept an enum typedef")
	}
}

func TestIndexTypedefIgnoresNonTypedefKind(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module bus_t;\nendmodule\n")
	if _, ok := ix.Typedef("bus_t"); ok {
		t.Fatalf("expected Typedef to ignore a module sharing a typedef's name")
	}
}

func TestFindDefinitionNoMatchAnywhere(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\nendmodule\n")
	if _, ok := ix.FindDefinition("file:///a.sv", 0, 0, "nope", "", false); ok {
		t.Fatalf("expected no match for an unknown name")
	}
}

func TestCompleteSymbolsFiltersByPrefix(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", `module leaf;
endmodule
class leaf_driver;
endclass
typedef enum {IDLE, RUNNING} state_t;
`)

	got := mustCompleteSymbols(ix, "le")
	if len(got) != 2 || got[0].Name != "leaf" || got[1].Name != "leaf_driver" {
		t.Fatalf("CompleteSymbols(le) = %+v, want [leaf leaf_driver] (sorted)", got)
	}
	if got[0].Kind != KindModule || got[1].Kind != KindClass {
		t.Fatalf("unexpected kinds: %+v", got)
	}
}

func TestCompleteSymbolsEmptyPrefixReturnsEverything(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module a;\nendmodule\nmodule b;\nendmodule\n")
	if got := mustCompleteSymbols(ix, ""); len(got) != 2 {
		t.Fatalf("CompleteSymbols(\"\") = %+v, want 2 symbols", got)
	}
}

func TestCompleteSymbolsNoMatch(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module leaf;\nendmodule\n")
	if got := mustCompleteSymbols(ix, "zzz"); len(got) != 0 {
		t.Fatalf("CompleteSymbols(zzz) = %+v, want none", got)
	}
}

func TestCompleteSymbolsDeduplicatesRepeatedNames(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", `class foo;
  extern function void bar();
endclass
function foo::bar();
endfunction
`)
	got := mustCompleteSymbols(ix, "bar")
	if len(got) != 1 || got[0].Name != "bar" {
		t.Fatalf("CompleteSymbols(bar) = %+v, want exactly one \"bar\" despite the prototype+body", got)
	}
}

func TestCompleteSymbolsIncludesEnumMembers(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "typedef enum {IDLE, RUNNING} state_t;\n")
	got := mustCompleteSymbols(ix, "RUN")
	if len(got) != 1 || got[0].Name != "RUNNING" || got[0].Kind != KindEnumMember {
		t.Fatalf("CompleteSymbols(RUN) = %+v, want [RUNNING (enum_member)]", got)
	}
}

func TestFileDeclarationsReturnsIndependentCopy(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\nendmodule\n")

	decls := ix.FileDeclarations("file:///a.sv")
	if len(decls) != 1 || decls[0].Name != "top" {
		t.Fatalf("FileDeclarations = %+v, want [top]", decls)
	}
	decls[0].Name = "mutated"

	fresh := ix.FileDeclarations("file:///a.sv")
	if fresh[0].Name != "top" {
		t.Fatalf("FileDeclarations should return an independent copy, got mutated state: %+v", fresh[0])
	}
}

func TestFileDeclarationsUnknownURI(t *testing.T) {
	ix := NewIndex()
	if decls := ix.FileDeclarations("file:///nope.sv"); len(decls) != 0 {
		t.Fatalf("expected no declarations for an unknown URI, got %+v", decls)
	}
}

func TestIsContainer(t *testing.T) {
	for _, kind := range []Kind{KindModule, KindInterface, KindProgram, KindClass, KindPackage, KindFunction, KindTask} {
		if !IsContainer(kind) {
			t.Fatalf("expected %q to be a container kind", kind)
		}
	}
	for _, kind := range []Kind{KindTypedef, KindEnumMember} {
		if IsContainer(kind) {
			t.Fatalf("expected %q to not be a container kind", kind)
		}
	}
}

func TestWorkspaceSymbolsSubstringMatch(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module leaf_driver;\nendmodule\n")
	ix.SetFile("file:///b.sv", "class other;\nendclass\n")

	got := mustWorkspaceSymbols(ix, "driver")
	if len(got) != 1 || got[0].Name != "leaf_driver" || got[0].URI != "file:///a.sv" {
		t.Fatalf("WorkspaceSymbols(driver) = %+v", got)
	}
}

func TestWorkspaceSymbolsReturnsEveryDeclarationSite(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module dup;\nendmodule\n")
	ix.SetFile("file:///b.sv", "module dup;\nendmodule\n")

	got := mustWorkspaceSymbols(ix, "dup")
	if len(got) != 2 {
		t.Fatalf("WorkspaceSymbols(dup) = %+v, want 2 (not deduplicated, unlike CompleteSymbols)", got)
	}
}

func TestWorkspaceSymbolsCaseInsensitive(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module AXI_master;\nendmodule\n")

	if got := mustWorkspaceSymbols(ix, "axi"); len(got) != 1 || got[0].Name != "AXI_master" {
		t.Fatalf("WorkspaceSymbols(axi) = %+v, want AXI_master", got)
	}
	if got := mustWorkspaceSymbols(ix, "MASTER"); len(got) != 1 {
		t.Fatalf("WorkspaceSymbols(MASTER) = %+v, want AXI_master", got)
	}
}

func TestWorkspaceSymbolsEmptyQueryReturnsEverything(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module a;\nendmodule\nmodule b;\nendmodule\n")
	if got := mustWorkspaceSymbols(ix, ""); len(got) != 2 {
		t.Fatalf("WorkspaceSymbols(\"\") = %+v, want 2", got)
	}
}

func TestFindOccurrences(t *testing.T) {
	text := "module top;\n  leaf u_leaf ();\n  leaf u_leaf2 ();\nendmodule\n"
	occ := FindOccurrences(text, "leaf")
	if len(occ) != 2 {
		t.Fatalf("FindOccurrences(leaf) = %+v, want 2 (the type name, not u_leaf/u_leaf2)", occ)
	}
	if occ[0].Line != 1 || occ[1].Line != 2 {
		t.Fatalf("unexpected occurrence lines: %+v", occ)
	}
}

func TestFindOccurrencesSkipsCommentsAndStrings(t *testing.T) {
	text := "// leaf\nmodule top;\n  initial $display(\"leaf\");\n  leaf u_leaf ();\nendmodule\n"
	occ := FindOccurrences(text, "leaf")
	if len(occ) != 1 || occ[0].Line != 3 {
		t.Fatalf("FindOccurrences(leaf) = %+v, want exactly one match on line 3", occ)
	}
}

func TestFindOccurrencesEmptyName(t *testing.T) {
	if occ := FindOccurrences("module top; endmodule", ""); occ != nil {
		t.Fatalf("expected no occurrences for an empty name, got %+v", occ)
	}
}

func TestHoverInfoResolvesScopeChain(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf(input logic clk);\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n  leaf u_leaf();\nendmodule\n")

	d, ok := ix.HoverInfo("file:///top.sv", 1, 3, "leaf", "", false)
	if !ok || d.Kind != KindModule || len(d.Ports()) != 1 || d.Ports()[0].Name != "clk" {
		t.Fatalf("HoverInfo(leaf) = %+v, %v", d, ok)
	}
}

func TestHoverInfoNoMatch(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\nendmodule\n")
	if _, ok := ix.HoverInfo("file:///a.sv", 0, 0, "nope", "", false); ok {
		t.Fatalf("expected no match for an unknown name")
	}
}

func TestHoverInfoResolvesFileScopeDeclarationWithNoEnclosingContainer(t *testing.T) {
	// A header whose entire content is one file-scope typedef, no
	// enclosing module/package -- innermostContaining never finds a
	// container to walk from, so this only resolves via the direct
	// self-reference check (lookupSelfRefLocked), not the scope-chain
	// walk. Regression guard: it must find a match.
	ix := NewIndex()
	ix.SetFile("file:///defs.svh", "typedef logic [7:0] bus_t;\n")

	d, ok := ix.HoverInfo("file:///defs.svh", 0, 20, "bus_t", "", false)
	if !ok || d.Kind != KindTypedef || d.Name != "bus_t" {
		t.Fatalf("HoverInfo(bus_t) = %+v, %v", d, ok)
	}
}

func TestFindDefinitionResolvesTypedefFromIncludedFile(t *testing.T) {
	// The scope-chain walk is bucket-local and typedef isn't in
	// IsGloballyReferenceable, so without the explicit "search this
	// file's own `include d files" step, a typedef pulled in via
	// `include would never resolve from the includer at all -- the
	// entire point of attributing it to its own file in the first place.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "typedef logic [7:0] bus_t;\n"}}
	})
	ix.SetFile("file:///top.sv", "`include \"defs.svh\"\nmodule top;\n  bus_t data;\nendmodule\n")

	locs, ok := ix.FindDefinition("file:///top.sv", 2, 4, "bus_t", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///defs.svh" {
		t.Fatalf("FindDefinition(bus_t) = %+v, %v", locs, ok)
	}
}

func TestFindDefinitionDoesNotLeakUnrelatedFilesIncludes(t *testing.T) {
	// b.sv doesn't `include defs.svh at all -- it must not resolve
	// bus_t just because some *other* file in the workspace does.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "typedef logic [7:0] bus_t;\n"}}
	})
	ix.SetFile("file:///top.sv", "`include \"defs.svh\"\nmodule top; endmodule\n")
	ix.SetFile("file:///b.sv", "module b;\n  bus_t data;\nendmodule\n")

	if _, ok := ix.FindDefinition("file:///b.sv", 1, 4, "bus_t", "", false); ok {
		t.Fatalf("expected bus_t not to resolve from b.sv, which never includes defs.svh")
	}
}

func TestFindDefinitionResolvesFunctionViaWildcardImportAtFileScope(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pa_pkg;
  function int foo();
  endfunction
endpackage
`)
	ix.SetFile("file:///main.sv", `import pa_pkg::*;
module top;
  localparam a = foo();
endmodule
`)

	locs, ok := ix.FindDefinition("file:///main.sv", 2, 18, "foo", "", false)
	if !ok || len(locs) != 1 {
		t.Fatalf("FindDefinition(foo) = %+v, %v", locs, ok)
	}
	if locs[0].URI != "file:///pkg.sv" || locs[0].Line != 1 {
		t.Fatalf("unexpected location: %+v", locs[0])
	}
}

func TestFindDefinitionResolvesViaWildcardImportInsideModuleBody(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pa_pkg;
  function int foo();
  endfunction
endpackage
`)
	ix.SetFile("file:///main.sv", `module top;
  import pa_pkg::*;
  localparam a = foo();
endmodule
`)

	locs, ok := ix.FindDefinition("file:///main.sv", 2, 18, "foo", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///pkg.sv" {
		t.Fatalf("FindDefinition(foo) = %+v, %v", locs, ok)
	}
}

func TestFindDefinitionResolvesViaSpecificMemberImport(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pa_pkg;
  function int foo();
  endfunction
endpackage
`)
	ix.SetFile("file:///main.sv", `import pa_pkg::foo;
module top;
  localparam a = foo();
endmodule
`)

	locs, ok := ix.FindDefinition("file:///main.sv", 2, 18, "foo", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///pkg.sv" {
		t.Fatalf("FindDefinition(foo) = %+v, %v", locs, ok)
	}
}

func TestFindDefinitionSpecificMemberImportDoesNotGrantOtherMembers(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pa_pkg;
  function int foo();
  endfunction
  function int bar();
  endfunction
endpackage
`)
	ix.SetFile("file:///main.sv", `import pa_pkg::foo;
module top;
  localparam a = bar();
endmodule
`)

	if _, ok := ix.FindDefinition("file:///main.sv", 2, 18, "bar", "", false); ok {
		t.Fatalf("expected bar not to resolve: only foo was specifically imported")
	}
}

func TestFindDefinitionLocalDeclarationShadowsWildcardImport(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pa_pkg;
  function int foo();
  endfunction
endpackage
`)
	ix.SetFile("file:///main.sv", `import pa_pkg::*;
module top;
  function int foo();
    return 1;
  endfunction
  localparam a = foo();
endmodule
`)

	locs, ok := ix.FindDefinition("file:///main.sv", 5, 18, "foo", "", false)
	if !ok || len(locs) != 1 {
		t.Fatalf("FindDefinition(foo) = %+v, %v; want exactly one local match", locs, ok)
	}
	if locs[0].URI != "file:///main.sv" {
		t.Fatalf("expected the local foo to shadow the wildcard-imported one, got %+v", locs[0])
	}
}

func TestFindDefinitionWildcardImportVisibilityScopedToModule(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pa_pkg;
  function int foo();
  endfunction
endpackage
`)
	ix.SetFile("file:///main.sv", `module A;
  import pa_pkg::*;
endmodule

module B;
  localparam a = foo();
endmodule
`)

	if _, ok := ix.FindDefinition("file:///main.sv", 5, 18, "foo", "", false); ok {
		t.Fatalf("expected foo not to resolve in module B: the wildcard import is only in module A's body")
	}
}

func TestFindDefinitionMultipleWildcardImportsSameMemberReturnsAllCandidates(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkga.sv", "package pa_pkg;\n  function int foo();\n  endfunction\nendpackage\n")
	ix.SetFile("file:///pkgb.sv", "package pb_pkg;\n  function int foo();\n  endfunction\nendpackage\n")
	ix.SetFile("file:///main.sv", `import pa_pkg::*;
import pb_pkg::*;
module top;
  localparam a = foo();
endmodule
`)

	locs, ok := ix.FindDefinition("file:///main.sv", 3, 18, "foo", "", false)
	if !ok || len(locs) != 2 {
		t.Fatalf("FindDefinition(foo) = %+v, %v; want both candidates returned", locs, ok)
	}
}

func TestFindDefinitionResolvesEnumMemberViaWildcardImport(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", "package pa_pkg;\n  typedef enum { RED, GREEN, BLUE } color_t;\nendpackage\n")
	ix.SetFile("file:///main.sv", `import pa_pkg::*;
module top;
  localparam c = RED;
endmodule
`)

	locs, ok := ix.FindDefinition("file:///main.sv", 2, 18, "RED", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///pkg.sv" {
		t.Fatalf("FindDefinition(RED) = %+v, %v", locs, ok)
	}
}

func TestFindDeclarationAlsoResolvesViaWildcardImport(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", `package pa_pkg;
  function int foo();
  endfunction
endpackage
`)
	ix.SetFile("file:///main.sv", `import pa_pkg::*;
module top;
  localparam a = foo();
endmodule
`)

	locs, ok := ix.FindDeclaration("file:///main.sv", 2, 18, "foo", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///pkg.sv" {
		t.Fatalf("FindDeclaration(foo) = %+v, %v", locs, ok)
	}
}

func TestOccurrences(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\n  leaf u_leaf();\nendmodule\n")
	ix.SetFile("file:///b.sv", "module leaf;\nendmodule\n")

	locs := ix.Occurrences("leaf")
	if len(locs) != 2 {
		t.Fatalf("Occurrences(leaf) = %+v, want 2", locs)
	}
}

func TestOccurrencesRemovedOnSetFile(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\n  leaf u_leaf();\nendmodule\n")
	ix.SetFile("file:///a.sv", "module top;\nendmodule\n") // rescan without the reference

	if locs := ix.Occurrences("leaf"); len(locs) != 0 {
		t.Fatalf("expected no occurrences of leaf after rescanning without it, got %+v", locs)
	}
}

func TestOccurrencesRemovedOnRemoveFile(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top;\n  leaf u_leaf();\nendmodule\n")
	ix.SetFile("file:///b.sv", "module leaf;\nendmodule\n")
	ix.RemoveFile("file:///b.sv")

	locs := ix.Occurrences("leaf")
	if len(locs) != 1 || locs[0].URI != "file:///a.sv" {
		t.Fatalf("expected only a.sv's occurrence of leaf after removing b.sv, got %+v", locs)
	}
}

func TestOccurrencesOrderedByURI(t *testing.T) {
	ix := NewIndex()
	// Insert out of URI order to make sure results are sorted, not just
	// echoing insertion order.
	ix.SetFile("file:///b.sv", "module leaf;\nendmodule\n")
	ix.SetFile("file:///a.sv", "module top;\n  leaf u_leaf();\nendmodule\n")

	locs := ix.Occurrences("leaf")
	if len(locs) != 2 || locs[0].URI != "file:///a.sv" || locs[1].URI != "file:///b.sv" {
		t.Fatalf("expected occurrences sorted by URI (a.sv before b.sv), got %+v", locs)
	}
}

func TestScopedOccurrencesRestrictsModuleInternalFunction(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", `module mod_a;
  function void helper();
  endfunction
  initial helper();
endmodule
`)
	ix.SetFile("file:///b.sv", `module mod_b;
  function void helper();
  endfunction
  initial helper();
endmodule
`)

	// "helper" on line 3 ("  initial helper();") of mod_a, resolved via
	// the scope chain to mod_a's own helper.
	locs := ix.ScopedOccurrences("file:///a.sv", 3, 12, "helper", "", false)
	if len(locs) != 2 {
		t.Fatalf("expected 2 occurrences (declaration + call) within mod_a only, got %+v", locs)
	}
	for _, l := range locs {
		if l.URI != "file:///a.sv" {
			t.Fatalf("expected only file:///a.sv occurrences, got %+v", locs)
		}
	}
}

func TestScopedOccurrencesRestrictsInstanceNameToItsOwnModule(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", `module leaf;
endmodule
module mod_a;
  leaf u_leaf();
  assign u_leaf.x = 1;
endmodule
module mod_b;
  leaf u_leaf();
  assign u_leaf.x = 1;
endmodule
`)

	// "u_leaf" at mod_a's usage site (line 4) must resolve to mod_a's own
	// instance -- not mod_b's identically-named, unrelated instance.
	locs := ix.ScopedOccurrences("file:///a.sv", 4, 10, "u_leaf", "", false)
	if len(locs) != 2 {
		t.Fatalf("expected 2 occurrences (declaration + usage) within mod_a only, got %+v", locs)
	}
	for _, l := range locs {
		if l.Line != 3 && l.Line != 4 {
			t.Fatalf("expected occurrences only on mod_a's own lines (3, 4), got %+v", locs)
		}
	}
}

func TestScopedOccurrencesModuleNameStaysWorkspaceWide(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///leaf.sv", "module leaf;\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n  leaf u_leaf();\nendmodule\n")

	locs := ix.ScopedOccurrences("file:///top.sv", 1, 3, "leaf", "", false)
	uris := map[string]bool{}
	for _, l := range locs {
		uris[l.URI] = true
	}
	if !uris["file:///leaf.sv"] || !uris["file:///top.sv"] {
		t.Fatalf("expected occurrences in both files (module names aren't scope-restricted), got %+v", locs)
	}
}

func TestScopedOccurrencesClassMemberStaysWorkspaceWide(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", `class foo;
  function void bar();
  endfunction
  function void caller();
    bar();
  endfunction
endclass
initial bar();
`)

	// "bar()" call inside caller (line 4) resolves via the scope chain to
	// foo's own bar -- but foo is a class, not a module/interface/
	// program, so this must stay workspace-wide.
	locs := ix.ScopedOccurrences("file:///a.sv", 4, 5, "bar", "", false)
	foundOutsideClass := false
	for _, l := range locs {
		if l.Line == 7 {
			foundOutsideClass = true
		}
	}
	if !foundOutsideClass {
		t.Fatalf("expected the occurrence outside the class to still be included (class members aren't scope-restricted), got %+v", locs)
	}
}

func TestScopedOccurrencesFileScopeFunctionStaysWorkspaceWide(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "function void util();\nendfunction\ninitial util();\n")
	ix.SetFile("file:///b.sv", "initial util();\n")

	locs := ix.ScopedOccurrences("file:///a.sv", 0, 15, "util", "", false)
	uris := map[string]bool{}
	for _, l := range locs {
		uris[l.URI] = true
	}
	if !uris["file:///a.sv"] || !uris["file:///b.sv"] {
		t.Fatalf("expected occurrences in both files (file-scope declarations aren't restricted), got %+v", locs)
	}
}

func TestScopedOccurrencesUnresolvedFallsBackToUnrestricted(t *testing.T) {
	ix := NewIndex()
	// "clk" is used and declared nowhere, so no Declaration scopes the query,
	// though the lexer-based occurrence scan still records it.
	ix.SetFile("file:///a.sv", "module top;\n  initial clk = 1;\nendmodule\n")
	ix.SetFile("file:///b.sv", "module other;\n  initial clk = 1;\nendmodule\n")

	locs := ix.ScopedOccurrences("file:///a.sv", 1, 10, "clk", "", false)
	uris := map[string]bool{}
	for _, l := range locs {
		uris[l.URI] = true
	}
	if !uris["file:///a.sv"] || !uris["file:///b.sv"] {
		t.Fatalf("expected unrestricted occurrences across both files, got %+v", locs)
	}
}

func TestSetFileWiresResolverFactoryAndRecordsDependencies(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "typedef logic [7:0] bus_t;\n"}}
	})
	ix.SetFile("file:///top.sv", "`include \"defs.svh\"\nmodule top;\n  bus_t data;\nendmodule\n")

	if _, ok := ix.Lookup("bus_t"); !ok {
		t.Fatalf("expected bus_t (from the `include) to be indexed")
	}
	deps := ix.Dependents("file:///defs.svh")
	if len(deps) != 1 || deps[0] != "file:///top.sv" {
		t.Fatalf("Dependents(defs.svh) = %v, want [top.sv]", deps)
	}
}

func TestSetFileWithoutResolverFactoryLeavesIncludesUnresolved(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///top.sv", "`include \"defs.svh\"\nmodule top; endmodule\n")

	if _, ok := ix.Lookup("top"); !ok {
		t.Fatalf("expected top to still be indexed despite the unresolved `include")
	}
	if deps := ix.Dependents("file:///defs.svh"); len(deps) != 0 {
		t.Fatalf("Dependents(defs.svh) = %v, want none", deps)
	}
}

func TestSetFileWiresInitialMacros(t *testing.T) {
	ix := NewIndex()
	ix.SetInitialMacros(map[string]string{"SYNTHESIS": ""})
	ix.SetFile("file:///top.sv", "`ifdef SYNTHESIS\nmodule synth_only; endmodule\n`endif\n")

	if _, ok := ix.Lookup("synth_only"); !ok {
		t.Fatalf("expected synth_only to be declared with SYNTHESIS defined via SetInitialMacros")
	}
}

func TestIncludesOfReturnsRecordedDependencies(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top; endmodule")
	ix.recordDependencies("file:///a.sv", []string{"file:///b.svh", "file:///c.svh"})

	got := ix.IncludesOf("file:///a.sv")
	if len(got) != 2 {
		t.Fatalf("IncludesOf(a.sv) = %v, want 2 entries", got)
	}
}

func TestIncludesOfEmptyForFileWithNoIncludes(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top; endmodule")
	if got := ix.IncludesOf("file:///a.sv"); len(got) != 0 {
		t.Fatalf("IncludesOf(a.sv) = %v, want none", got)
	}
}

func TestDependentsFindsDirectIncluder(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top; endmodule")
	ix.recordDependencies("file:///a.sv", []string{"file:///b.svh"})

	deps := ix.Dependents("file:///b.svh")
	if len(deps) != 1 || deps[0] != "file:///a.sv" {
		t.Fatalf("Dependents(b.svh) = %v, want [a.sv]", deps)
	}
}

func TestDependentsEmptyForUnreferencedFile(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top; endmodule")
	if deps := ix.Dependents("file:///nothing-includes-this.svh"); len(deps) != 0 {
		t.Fatalf("Dependents = %v, want none", deps)
	}
}

func TestDependentsFindsMultipleIncluders(t *testing.T) {
	// b.svh included by both a.sv and c.sv -- covers the "one file's
	// header is shared workspace-wide" case a single-includer test
	// wouldn't catch.
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module a; endmodule")
	ix.SetFile("file:///c.sv", "module c; endmodule")
	ix.recordDependencies("file:///a.sv", []string{"file:///b.svh"})
	ix.recordDependencies("file:///c.sv", []string{"file:///b.svh"})

	deps := ix.Dependents("file:///b.svh")
	if len(deps) != 2 {
		t.Fatalf("Dependents(b.svh) = %v, want 2 entries", deps)
	}
}

func TestDependentsUpdatesOnRescan(t *testing.T) {
	// a.sv drops its include of b.svh on rescan -- recordDependencies
	// must replace, not accumulate, uri's prior dependency set.
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top; endmodule")
	ix.recordDependencies("file:///a.sv", []string{"file:///b.svh"})
	ix.recordDependencies("file:///a.sv", nil)

	if deps := ix.Dependents("file:///b.svh"); len(deps) != 0 {
		t.Fatalf("Dependents(b.svh) = %v, want none after a.sv dropped the include", deps)
	}
}

func TestRemoveFileClearsItsDependencies(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top; endmodule")
	ix.recordDependencies("file:///a.sv", []string{"file:///b.svh"})
	ix.RemoveFile("file:///a.sv")

	if deps := ix.Dependents("file:///b.svh"); len(deps) != 0 {
		t.Fatalf("Dependents(b.svh) = %v, want none after a.sv was removed", deps)
	}
}

func TestIndexHoldsEveryScannedFile(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module a; endmodule")
	ix.SetFile("file:///b.sv", "module b; endmodule")

	if got, want := sortedKeys(ix.files), []string{"file:///a.sv", "file:///b.sv"}; !slices.Equal(got, want) {
		t.Fatalf("indexed %v, want %v", got, want)
	}
}

func TestIndexForgetsARemovedFile(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module a; endmodule")
	ix.RemoveFile("file:///a.sv")

	if len(ix.files) != 0 {
		t.Fatalf("still indexed after RemoveFile: %v", sortedKeys(ix.files))
	}
}

func TestIndexDiagnosticsReturnsScanErrors(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "42;\nmodule top; endmodule\n")

	if diags := ix.Diagnostics("file:///a.sv"); len(diags) == 0 {
		t.Fatalf("expected at least one diagnostic for the malformed '42;'")
	}
}

func TestIndexDiagnosticsEmptyForCleanFile(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module top; endmodule")

	if diags := ix.Diagnostics("file:///a.sv"); len(diags) != 0 {
		t.Fatalf("Diagnostics() = %+v, want none", diags)
	}
}

func TestIndexDiagnosticsClearOnRescanWithoutErrors(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "42;\nmodule top; endmodule\n")
	if diags := ix.Diagnostics("file:///a.sv"); len(diags) == 0 {
		t.Fatalf("expected an initial diagnostic")
	}

	ix.SetFile("file:///a.sv", "module top; endmodule\n")
	if diags := ix.Diagnostics("file:///a.sv"); len(diags) != 0 {
		t.Fatalf("expected diagnostics to clear after rescanning well-formed text, got %+v", diags)
	}
}

func TestIndexDiagnosticsClearedOnRemoveFile(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "42;\nmodule top; endmodule\n")
	ix.RemoveFile("file:///a.sv")

	if diags := ix.Diagnostics("file:///a.sv"); len(diags) != 0 {
		t.Fatalf("Diagnostics() = %+v, want none after RemoveFile", diags)
	}
}

func TestIndexDiagnosticsAttributedToIncludedFile(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "42;\n"}}
	})
	ix.SetFile("file:///top.sv", "`include \"defs.svh\"\nmodule top; endmodule\n")

	if diags := ix.Diagnostics("file:///defs.svh"); len(diags) == 0 {
		t.Fatalf("expected defs.svh's own malformed content to produce a diagnostic on defs.svh")
	}
	if diags := ix.Diagnostics("file:///top.sv"); len(diags) != 0 {
		t.Fatalf("expected top.sv itself to have no diagnostics, got %+v", diags)
	}
}

func TestSetFileReturnsTouchedURIs(t *testing.T) {
	ix := NewIndex()
	touched := ix.SetFile("file:///a.sv", "module top; endmodule")
	if len(touched) != 1 || touched[0] != "file:///a.sv" {
		t.Fatalf("SetFile touchedURIs = %v, want [file:///a.sv]", touched)
	}
}

func TestSetFileReturnsTouchedURIsAcrossIncludeWithDeclarationsAndErrors(t *testing.T) {
	// defs.svh has both a real declaration and a malformed statement --
	// it should appear in touchedURIs exactly once, from either source.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "typedef logic bus_t;\n42;\n"}}
	})
	touched := ix.SetFile("file:///top.sv", "`include \"defs.svh\"\nmodule top; endmodule\n")

	want := map[string]bool{"file:///top.sv": true, "file:///defs.svh": true}
	if len(touched) != len(want) {
		t.Fatalf("touchedURIs = %v, want %v", touched, want)
	}
	for _, uri := range touched {
		if !want[uri] {
			t.Fatalf("unexpected URI %s in touchedURIs", uri)
		}
	}
}

// mustCompleteSymbols/mustWorkspaceSymbols call the uncapped form (limit 0)
// and drop the truncated flag, which is always false there -- the shape
// these tests were written against, before the cap moved into the index.
// Tests that care about capping pass a real limit and check the flag; see
// TestCompleteSymbolsRespectsLimit.
func mustCompleteSymbols(ix *Index, prefix string) []Symbol {
	syms, _ := ix.CompleteSymbols(prefix, 0)
	return syms
}

func mustWorkspaceSymbols(ix *Index, query string) []SymbolLocation {
	syms, _ := ix.WorkspaceSymbols(query, 0)
	return syms
}

// A package body split across a .sv that opens the package and one or
// more .svh headers is an ordinary layout, and the members that arrive
// through the `include must be visible to package-member lookup:
// walkDecls has to drop their cross-file Parent link, so childRefsLocked
// does not see them as children of the package. These exercise both
// directions of the membership the memberLink side channel restores.

// pkgWithHeaderIndex builds the canonical split-package workspace:
// pkg_cfg opens in its own .sv with one inline typedef and pulls two more
// in from headers, and mod_top references them by qualifier.
func pkgWithHeaderIndex() *Index {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{
			"cfg_types.svh": "  typedef enum { MODE_A, MODE_B } t_mode;\n",
			"cfg_defs.svh": "  typedef struct {\n" +
				"    t_mode       mode;\n" +
				"    t_inline_cfg base;\n" +
				"  } t_header_cfg;\n",
		}}
	})
	ix.SetFile("file:///pkg_cfg.sv", "package pkg_cfg;\n"+
		"  typedef struct { int fieldB; } t_inline_cfg;\n"+
		"  `include \"cfg_types.svh\"\n"+
		"  `include \"cfg_defs.svh\"\n"+
		"endpackage\n")
	ix.SetFile("file:///mod_top.sv", "module mod_top #(\n"+
		"    pkg_cfg::t_inline_cfg P1,\n"+
		"    pkg_cfg::t_header_cfg P2\n"+
		"  ) ();\nendmodule\n")
	return ix
}

func TestHoverInfoResolvesQualifiedPackageMemberFromIncludedFile(t *testing.T) {
	ix := pkgWithHeaderIndex()

	d, ok := ix.HoverInfo("file:///mod_top.sv", 2, 13, "t_header_cfg", "pkg_cfg", true)
	if !ok || d.Kind != KindTypedef || d.Name != "t_header_cfg" {
		t.Fatalf("HoverInfo(pkg_cfg::t_header_cfg) = %+v, %v", d, ok)
	}
	if d.TypedefKind() != "struct" {
		t.Fatalf("expected the struct typedef itself, got TypedefKind %q", d.TypedefKind())
	}

	// The inline sibling, which never lost its Parent link, must still
	// resolve the same way -- the whole symptom was these two behaving
	// differently within one parameter list.
	if _, ok := ix.HoverInfo("file:///mod_top.sv", 1, 13, "t_inline_cfg", "pkg_cfg", true); !ok {
		t.Fatalf("expected the inline package member to keep resolving")
	}
}

func TestFindDefinitionResolvesQualifiedPackageMemberToItsHeader(t *testing.T) {
	ix := pkgWithHeaderIndex()

	locs, ok := ix.FindDefinition("file:///mod_top.sv", 2, 13, "t_header_cfg", "pkg_cfg", true)
	if !ok || len(locs) != 1 {
		t.Fatalf("FindDefinition(pkg_cfg::t_header_cfg) = %+v, %v", locs, ok)
	}
	if locs[0].URI != "file:///cfg_defs.svh" {
		t.Fatalf("expected the declaration's own header, got %+v", locs[0])
	}
}

func TestWildcardImportSeesPackageMemberFromIncludedFile(t *testing.T) {
	ix := pkgWithHeaderIndex()
	ix.SetFile("file:///wild.sv", "import pkg_cfg::*;\nmodule wild;\n  t_header_cfg cfg;\n  t_inline_cfg base;\nendmodule\n")

	if _, ok := ix.HoverInfo("file:///wild.sv", 2, 2, "t_header_cfg", "", false); !ok {
		t.Fatalf("expected the included package member to resolve through import pkg_cfg::*")
	}
	if _, ok := ix.HoverInfo("file:///wild.sv", 3, 2, "t_inline_cfg", "", false); !ok {
		t.Fatalf("expected the inline package member to keep resolving through the wildcard import")
	}
}

func TestSpecificImportSeesPackageMemberFromIncludedFile(t *testing.T) {
	ix := pkgWithHeaderIndex()
	ix.SetFile("file:///specific.sv", "import pkg_cfg::t_header_cfg;\nmodule m;\n  t_header_cfg cfg;\nendmodule\n")

	if _, ok := ix.HoverInfo("file:///specific.sv", 2, 2, "t_header_cfg", "", false); !ok {
		t.Fatalf("expected import pkg_cfg::t_header_cfg to name the included member")
	}
}

func TestResolvesFromInsideAnIncludedHeaderIntoItsPackage(t *testing.T) {
	// The mirror direction: a declaration written in the header is
	// lexically inside the package, so the package's other members are in
	// scope for it -- both the ones typed inline in pkg_cfg.sv and the
	// ones in a *sibling* header of the same package.
	ix := pkgWithHeaderIndex()

	locs, ok := ix.FindDefinition("file:///cfg_defs.svh", 2, 4, "t_inline_cfg", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///pkg_cfg.sv" {
		t.Fatalf("FindDefinition(t_inline_cfg from the header) = %+v, %v", locs, ok)
	}

	locs, ok = ix.FindDefinition("file:///cfg_defs.svh", 1, 4, "t_mode", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///cfg_types.svh" {
		t.Fatalf("FindDefinition(t_mode from a sibling header) = %+v, %v", locs, ok)
	}
}

func TestResolvesFromInsideAnIncludedHeaderThroughThePackagesImport(t *testing.T) {
	// A header pulled into a package body sees what the package itself
	// imports -- the "package pkg; import common::*; `include ..." shape.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{
			"cfg_defs.svh": "  typedef struct { t_common c; } t_header_cfg;\n",
		}}
	})
	ix.SetFile("file:///common_pkg.sv", "package common_pkg;\n  typedef logic [7:0] t_common;\nendpackage\n")
	ix.SetFile("file:///pkg_cfg.sv", "package pkg_cfg;\n  import common_pkg::*;\n  `include \"cfg_defs.svh\"\nendpackage\n")

	locs, ok := ix.FindDefinition("file:///cfg_defs.svh", 0, 19, "t_common", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///common_pkg.sv" {
		t.Fatalf("FindDefinition(t_common from the header) = %+v, %v", locs, ok)
	}
}

func TestIncludeAtFileScopeIsNotAPackageMember(t *testing.T) {
	// The `include sits before the package, not inside its body, so
	// nothing it brings in is a member of that package -- the precision
	// that keeps "pkg_cfg::" from resolving against every header the
	// package's file happens to pull in first.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"other.svh": "typedef logic [7:0] t_other;\n"}}
	})
	ix.SetFile("file:///pkg_cfg.sv", "`include \"other.svh\"\npackage pkg_cfg;\n  typedef struct { int fieldB; } t_inline_cfg;\nendpackage\n")

	if _, ok := ix.FindDefinition("file:///mod.sv", 0, 0, "t_other", "pkg_cfg", true); ok {
		t.Fatalf("expected a file-scope `include not to become a member of the file's package")
	}
}

func TestIncludedMemberResolvesFromEveryPackageIncludingIt(t *testing.T) {
	// Textual inclusion into two package bodies makes the declaration a
	// member of both; there's one bucket for it, so both qualifiers land
	// on the same location.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"shared.svh": "  typedef logic [7:0] t_shared;\n"}}
	})
	ix.SetFile("file:///pkg_a.sv", "package pkg_a;\n  `include \"shared.svh\"\nendpackage\n")
	ix.SetFile("file:///pkg_b.sv", "package pkg_b;\n  `include \"shared.svh\"\nendpackage\n")

	for _, pkg := range []string{"pkg_a", "pkg_b"} {
		locs, ok := ix.FindDefinition("file:///mod.sv", 0, 0, "t_shared", pkg, true)
		if !ok || len(locs) != 1 || locs[0].URI != "file:///shared.svh" {
			t.Fatalf("FindDefinition(%s::t_shared) = %+v, %v", pkg, locs, ok)
		}
	}
}

func TestRescanningOneIncluderLeavesAnotherPackagesMembershipAlone(t *testing.T) {
	// Membership is retracted per scanning file: pkg_a dropping its
	// `include says nothing about pkg_b's, even though both recorded a
	// link to the same header.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"shared.svh": "  typedef logic [7:0] t_shared;\n"}}
	})
	ix.SetFile("file:///pkg_a.sv", "package pkg_a;\n  `include \"shared.svh\"\nendpackage\n")
	ix.SetFile("file:///pkg_b.sv", "package pkg_b;\n  `include \"shared.svh\"\nendpackage\n")

	ix.SetFile("file:///pkg_a.sv", "package pkg_a;\nendpackage\n")

	if _, ok := ix.FindDefinition("file:///mod.sv", 0, 0, "t_shared", "pkg_a", true); ok {
		t.Fatalf("expected pkg_a::t_shared to stop resolving once pkg_a dropped its `include")
	}
	if _, ok := ix.FindDefinition("file:///mod.sv", 0, 0, "t_shared", "pkg_b", true); !ok {
		t.Fatalf("expected pkg_b::t_shared to be unaffected by pkg_a's rescan")
	}

	ix.RemoveFile("file:///pkg_b.sv")
	if _, ok := ix.FindDefinition("file:///mod.sv", 0, 0, "t_shared", "pkg_b", true); ok {
		t.Fatalf("expected pkg_b::t_shared to stop resolving once pkg_b was removed")
	}
}

func TestQualifiedLookupSurvivesAStandaloneRescanOfTheHeader(t *testing.T) {
	// Opening the header in the editor gives it its own SetFile call,
	// which rewrites its declaration bucket with no idea it's a package
	// body (see SetFile's doc comment). The membership lives beside the
	// buckets rather than inside them precisely so it survives that.
	ix := pkgWithHeaderIndex()
	ix.SetFile("file:///cfg_defs.svh", "  typedef struct {\n    int fieldA;\n  } t_header_cfg;\n")

	if _, ok := ix.HoverInfo("file:///mod_top.sv", 2, 13, "t_header_cfg", "pkg_cfg", true); !ok {
		t.Fatalf("expected pkg_cfg::t_header_cfg to keep resolving while its header is open")
	}
}

func TestScopedOccurrencesOnAnIncludedPackageMemberStaysUnrestricted(t *testing.T) {
	// Resolution succeeds through the memberLink, but the declaration
	// carries Parent -1 in its own bucket, so containerScopeLocked
	// declines to restrict and rename returns the workspace-wide
	// occurrence list.
	ix := pkgWithHeaderIndex()
	// Occurrence data for a file only ever comes from its own direct
	// SetFile call, which the server issues for every include-discovered
	// file (see scanIncludeDiscoveredFiles in internal/lspserver).
	ix.SetFile("file:///cfg_defs.svh", "  typedef struct {\n    t_mode       mode;\n    t_inline_cfg base;\n  } t_header_cfg;\n")

	locs := ix.ScopedOccurrences("file:///mod_top.sv", 2, 13, "t_header_cfg", "pkg_cfg", true)
	uris := map[string]bool{}
	for _, l := range locs {
		uris[l.URI] = true
	}
	if !uris["file:///cfg_defs.svh"] || !uris["file:///mod_top.sv"] {
		t.Fatalf("expected occurrences in both the header and the referencing file, got %+v", locs)
	}
}

func TestFindDefinitionResolvesFileScopeTypedefFromInsideAModule(t *testing.T) {
	// The scope-chain walk terminates on Parent -1, which is also what
	// file scope is, so the outermost rung needs its own pass -- without
	// it a typedef and a module side by side in one file don't see each
	// other.
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "typedef logic [7:0] bus_t;\nmodule top;\n  bus_t data;\nendmodule\n")

	locs, ok := ix.FindDefinition("file:///a.sv", 2, 2, "bus_t", "", false)
	if !ok || len(locs) != 1 || locs[0].Line != 0 {
		t.Fatalf("FindDefinition(bus_t) = %+v, %v", locs, ok)
	}
}

// An import statement lands in the bucket of the file it's written in,
// exactly like a declaration, so one written in a header must be made
// visible to the file that `include s it -- after preprocessing it's just an
// import sitting in the includer.

const commonPkgSrc = "package common_pkg;\n  typedef logic [7:0] t_common;\n  typedef logic t_other;\nendpackage\n"

func TestImportInAnIncludedHeaderIsVisibleToTheIncluder(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"imports.svh": "import common_pkg::*;\n"}}
	})
	ix.SetFile("file:///common_pkg.sv", commonPkgSrc)
	ix.SetFile("file:///top.sv", "`include \"imports.svh\"\nmodule top;\n  t_common c;\nendmodule\n")

	locs, ok := ix.FindDefinition("file:///top.sv", 2, 2, "t_common", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///common_pkg.sv" {
		t.Fatalf("FindDefinition(t_common) = %+v, %v", locs, ok)
	}
}

func TestImportInAHeaderIncludedIntoAPackageIsVisibleInThatPackagesFile(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"imports.svh": "import common_pkg::*;\n"}}
	})
	ix.SetFile("file:///common_pkg.sv", commonPkgSrc)
	ix.SetFile("file:///pkg_cfg.sv", "package pkg_cfg;\n  `include \"imports.svh\"\n  typedef t_common t_alias;\nendpackage\n")

	locs, ok := ix.FindDefinition("file:///pkg_cfg.sv", 2, 10, "t_common", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///common_pkg.sv" {
		t.Fatalf("FindDefinition(t_common) = %+v, %v", locs, ok)
	}
}

func TestImportFromOneHeaderIsVisibleInASiblingHeaderOfTheSamePackage(t *testing.T) {
	// One header carries the package's imports, another uses them -- the
	// reference and the import statement are in two different files, and
	// neither is the file that opens the package.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{
			"imports.svh": "import common_pkg::*;\n",
			"defs.svh":    "  typedef t_common t_alias;\n",
		}}
	})
	ix.SetFile("file:///common_pkg.sv", commonPkgSrc)
	ix.SetFile("file:///pkg_cfg.sv", "package pkg_cfg;\n  `include \"imports.svh\"\n  `include \"defs.svh\"\nendpackage\n")

	locs, ok := ix.FindDefinition("file:///defs.svh", 0, 10, "t_common", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///common_pkg.sv" {
		t.Fatalf("FindDefinition(t_common) = %+v, %v", locs, ok)
	}
}

func TestSpecificImportThroughAnIncludeGrantsOnlyThatName(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"imports.svh": "import common_pkg::t_common;\n"}}
	})
	ix.SetFile("file:///common_pkg.sv", commonPkgSrc)
	ix.SetFile("file:///top.sv", "`include \"imports.svh\"\nmodule top;\n  t_common c;\n  t_other o;\nendmodule\n")

	if _, ok := ix.FindDefinition("file:///top.sv", 2, 2, "t_common", "", false); !ok {
		t.Fatalf("expected the specifically imported name to resolve")
	}
	if _, ok := ix.FindDefinition("file:///top.sv", 3, 2, "t_other", "", false); ok {
		t.Fatalf("expected a name the specific import doesn't grant to stay unresolved")
	}
}

func TestContainerScopedImportInAHeaderDoesNotLeakToTheIncluder(t *testing.T) {
	// The import is inside a module declared in the header, so it's that
	// module's, not the includer's -- only a header's file-scope imports
	// carry across.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{
			"helper.svh": "module helper;\n  import common_pkg::*;\nendmodule\n",
		}}
	})
	ix.SetFile("file:///common_pkg.sv", commonPkgSrc)
	ix.SetFile("file:///top.sv", "`include \"helper.svh\"\nmodule top;\n  t_common c;\nendmodule\n")

	if _, ok := ix.FindDefinition("file:///top.sv", 2, 2, "t_common", "", false); ok {
		t.Fatalf("expected an import scoped to a container inside the header not to leak")
	}
}

func TestImportInAHeaderIsNotVisibleToAFileThatDoesNotIncludeIt(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"imports.svh": "import common_pkg::*;\n"}}
	})
	ix.SetFile("file:///common_pkg.sv", commonPkgSrc)
	ix.SetFile("file:///top.sv", "`include \"imports.svh\"\nmodule top; endmodule\n")
	ix.SetFile("file:///b.sv", "module b;\n  t_common c;\nendmodule\n")

	if _, ok := ix.FindDefinition("file:///b.sv", 1, 2, "t_common", "", false); ok {
		t.Fatalf("expected b.sv not to see an import it never included")
	}
}

func TestIncludedImportStopsResolvingWhenTheIncludeGoesAway(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"imports.svh": "import common_pkg::*;\n"}}
	})
	ix.SetFile("file:///common_pkg.sv", commonPkgSrc)
	ix.SetFile("file:///top.sv", "`include \"imports.svh\"\nmodule top;\n  t_common c;\nendmodule\n")
	if _, ok := ix.FindDefinition("file:///top.sv", 2, 2, "t_common", "", false); !ok {
		t.Fatalf("expected t_common to resolve while the `include is there")
	}

	ix.SetFile("file:///top.sv", "module top;\n  t_common c;\nendmodule\n")

	if _, ok := ix.FindDefinition("file:///top.sv", 1, 2, "t_common", "", false); ok {
		t.Fatalf("expected t_common to stop resolving once top.sv dropped its `include")
	}
}

func TestDirectImportWinsOverOneReachedThroughAnInclude(t *testing.T) {
	// Both packages declare "foo". The import written in top.sv itself is
	// the more specific statement of intent, so the included one isn't
	// consulted at all and the result stays unambiguous.
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"imports.svh": "import pkg_a::*;\n"}}
	})
	ix.SetFile("file:///pkg_a.sv", "package pkg_a;\n  typedef logic foo;\nendpackage\n")
	ix.SetFile("file:///pkg_b.sv", "package pkg_b;\n  typedef logic foo;\nendpackage\n")
	ix.SetFile("file:///top.sv", "`include \"imports.svh\"\nimport pkg_b::*;\nmodule top;\n  foo f;\nendmodule\n")

	locs, ok := ix.FindDefinition("file:///top.sv", 3, 2, "foo", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///pkg_b.sv" {
		t.Fatalf("FindDefinition(foo) = %+v, %v", locs, ok)
	}
}

// recordDependencies replaces uri's dependency set directly, bypassing a
// real Scan. It lives here rather than in index.go because nothing in
// production ever calls it -- SetFile records dependencies inline via
// recordDependenciesLocked -- and these tests want to exercise Dependents/
// IncludesOf against a hand-built graph without standing up an
// IncludeResolver and matching source files for every case.
func (ix *Index) recordDependencies(uri string, deps []string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.recordDependenciesLocked(uri, deps)
}

// buildWideIndex indexes n modules named mod_%05d in one file, the shape a
// large workspace presents to an unfiltered symbol query.
func buildWideIndex(n int) *Index {
	ix := NewIndex()
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "module mod_%05d;\nendmodule\n", i)
	}
	ix.SetFile("file:///wide.sv", b.String())
	return ix
}

func TestCompleteSymbolsRespectsLimit(t *testing.T) {
	ix := buildWideIndex(50)

	syms, truncated := ix.CompleteSymbols("mod_", 10)
	if len(syms) != 10 {
		t.Fatalf("got %d symbols, want 10", len(syms))
	}
	if !truncated {
		t.Errorf("truncated = false, want true (50 matches, limit 10)")
	}
	// The cap must keep the FIRST ten by name, not an arbitrary ten.
	for i, sym := range syms {
		if want := fmt.Sprintf("mod_%05d", i); sym.Name != want {
			t.Fatalf("syms[%d] = %q, want %q", i, sym.Name, want)
		}
	}

	all, truncated := ix.CompleteSymbols("mod_", 100)
	if len(all) != 50 || truncated {
		t.Errorf("limit above the match count: got %d symbols, truncated=%v; want 50, false", len(all), truncated)
	}
}

func TestWorkspaceSymbolsRespectsLimit(t *testing.T) {
	ix := buildWideIndex(50)

	syms, truncated := ix.WorkspaceSymbols("mod_", 10)
	if len(syms) != 10 || !truncated {
		t.Fatalf("got %d symbols, truncated=%v; want 10, true", len(syms), truncated)
	}
	for i, sym := range syms {
		if want := fmt.Sprintf("mod_%05d", i); sym.Name != want {
			t.Fatalf("syms[%d] = %q, want %q", i, sym.Name, want)
		}
	}
}

// The truncation point must not move between identical requests: the index
// iterates maps, so anything the ordering doesn't fully determine leaks that
// nondeterminism into which results survive the cut.
func TestWorkspaceSymbolsCutIsDeterministic(t *testing.T) {
	ix := NewIndex()
	// Same name, same file, several declaration sites -- the case that
	// ordering by (name, uri) alone leaves unresolved.
	ix.SetFile("file:///dup.sv", "module dup;\nendmodule\nmodule dup;\nendmodule\nmodule dup;\nendmodule\n")

	first, _ := ix.WorkspaceSymbols("dup", 2)
	for range 50 {
		got, _ := ix.WorkspaceSymbols("dup", 2)
		if len(got) != len(first) {
			t.Fatalf("result length varied: %d vs %d", len(got), len(first))
		}
		for i := range got {
			if got[i] != first[i] {
				t.Fatalf("result varied between identical calls: %+v vs %+v", got[i], first[i])
			}
		}
	}
}

// An empty query matches every declaration in the workspace, which is what
// a symbol picker sends the moment it opens. Memory here should track the
// limit, not the workspace: building all 50k matches to return 500 of them
// cost ~17MB and 3x the time before the cut moved into the index.
func BenchmarkWorkspaceSymbolsEmptyQuery(b *testing.B) {
	ix := buildWideIndex(50000)
	b.ResetTimer()
	for range b.N {
		ix.WorkspaceSymbols("", 500)
	}
}

// A short prefix that every one of 50k names matches: completion's worst
// case, and the one an editor hits on the first character typed.
func BenchmarkCompleteSymbolsWidePrefix(b *testing.B) {
	ix := buildWideIndex(50000)
	b.ResetTimer()
	for range b.N {
		ix.CompleteSymbols("mod_", 200)
	}
}

// A prefix only a handful of 50k names match, so the cost is finding them
// rather than ranking them.
func BenchmarkCompleteSymbolsNarrowPrefix(b *testing.B) {
	ix := buildWideIndex(50000)
	b.ResetTimer()
	for range b.N {
		ix.CompleteSymbols("mod_4999", 200)
	}
}

// The reported collision: a struct field whose name is also an unrelated
// module's port. Before ScopedOccurrencesForStructField the field query
// resolved to nothing and fell back to the unscoped, name-wide list, so
// find-references on it crossed into a module with no relation to the
// receiver's type at all.
func structFieldCollisionIndex(t *testing.T) *Index {
	t.Helper()
	ix := NewIndex()
	ix.SetFile("file:///pkg_types.sv", "package pkg_types;\n  typedef struct packed {\n    logic [3:0] ckSideband;\n  } ty_bundle;\nendpackage\n")
	ix.SetFile("file:///consumer.sv", "module mod_consumer (\n  input pkg_types::ty_bundle st_FromClock\n);\n  logic result;\n  assign result = st_FromClock.ckSideband[0];\nendmodule\n")
	ix.SetFile("file:///unrelated.sv", "module mod_unrelated (\n  input logic [3:0] ckSideband\n);\nendmodule\n")
	ix.SetFile("file:///wrapper.sv", "module mod_unrelated_wrapper;\n  logic [3:0] sig;\n  mod_unrelated u_unrelated (.ckSideband(sig));\nendmodule\n")
	return ix
}

func TestScopedOccurrencesForStructFieldExcludesUnrelatedSameNamedPort(t *testing.T) {
	ix := structFieldCollisionIndex(t)

	// Cursor on "ckSideband" in "st_FromClock.ckSideband", consumer.sv line 4.
	locs, ok := ix.ScopedOccurrencesForStructField("file:///consumer.sv", 4, 31, "st_FromClock", "", false, "ckSideband")
	if !ok {
		t.Fatalf("expected the struct-field path to apply")
	}
	for _, l := range locs {
		if l.URI == "file:///unrelated.sv" || l.URI == "file:///wrapper.sv" {
			t.Fatalf("unrelated occurrence leaked into the result: %+v (all: %+v)", l, locs)
		}
	}
	var sawAccess, sawDecl bool
	for _, l := range locs {
		switch l.URI {
		case "file:///consumer.sv":
			sawAccess = true
		case "file:///pkg_types.sv":
			sawDecl = true
		}
	}
	if !sawAccess {
		t.Fatalf("expected the field access itself, got %+v", locs)
	}
	if !sawDecl {
		t.Fatalf("expected the field's own declaration inside the typedef, got %+v", locs)
	}
}

func TestScopedOccurrencesForStructFieldDeclinesWhenReceiverIsNotAStruct(t *testing.T) {
	ix := structFieldCollisionIndex(t)

	// "result" is a plain logic, not a struct -- the caller must fall back.
	if _, ok := ix.ScopedOccurrencesForStructField("file:///consumer.sv", 4, 31, "result", "", false, "ckSideband"); ok {
		t.Fatalf("expected the struct-field path to decline for a non-struct receiver")
	}
	// An unresolvable receiver declines too.
	if _, ok := ix.ScopedOccurrencesForStructField("file:///consumer.sv", 4, 31, "no_such_signal", "", false, "ckSideband"); ok {
		t.Fatalf("expected the struct-field path to decline for an unresolved receiver")
	}
	// So does a name that isn't a field of the receiver's struct.
	if _, ok := ix.ScopedOccurrencesForStructField("file:///consumer.sv", 4, 31, "st_FromClock", "", false, "notAField"); ok {
		t.Fatalf("expected the struct-field path to decline for a non-member name")
	}
}

// Deleting an `include line must retract what that header contributed: its
// declarations and its diagnostics, and the header must be in touchedURIs so
// the server republishes to clear them.
func TestSetFileRetractsAnIncludeThatIsNoLongerThere(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "typedef logic [7:0] bus_t;\nbroken syntax here ;\n"}}
	})
	ix.SetFile("file:///top.sv", "`include \"defs.svh\"\nmodule top;\nendmodule\n")

	if _, ok := ix.Lookup("bus_t"); !ok {
		t.Fatalf("expected bus_t to be indexed while the include is present")
	}
	if len(ix.Diagnostics("file:///defs.svh")) == 0 {
		t.Fatalf("expected the header's own diagnostics to be recorded")
	}

	touched := ix.SetFile("file:///top.sv", "module top;\nendmodule\n")

	if _, ok := ix.Lookup("bus_t"); ok {
		t.Fatalf("bus_t still resolves after its header stopped being included")
	}
	if diags := ix.Diagnostics("file:///defs.svh"); len(diags) != 0 {
		t.Fatalf("stale diagnostics survived on the dropped header: %+v", diags)
	}
	if !slices.Contains(touched, "file:///defs.svh") {
		t.Fatalf("the dropped header must be touched so the server republishes it, got %v", touched)
	}
}

// A named connection inside a dropped header must stop counting as a
// reference to the port it connects, or renaming the port writes an edit
// into a file the build no longer reads.
func TestSetFileRetractsConnectionSitesOfADroppedInclude(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"inst.svh": "leaf u0 (.clk(c));\n"}}
	})
	ix.SetFile("file:///leaf.sv", "module leaf(input logic clk);\nendmodule\n")
	ix.SetFile("file:///top.sv", "module top;\n`include \"inst.svh\"\nendmodule\n")

	inHeader := func() bool {
		return slices.ContainsFunc(ix.ScopedOccurrencesForInstantiationConnection("leaf", "clk"), func(l Location) bool {
			return l.URI == "file:///inst.svh"
		})
	}
	if !inHeader() {
		t.Fatalf("expected the header's connection site while the include is present")
	}

	ix.SetFile("file:///top.sv", "module top;\nendmodule\n")

	if inHeader() {
		t.Fatalf("the dropped header's connection site still counts as a reference: %+v",
			ix.ScopedOccurrencesForInstantiationConnection("leaf", "clk"))
	}
}

// A header two files include must survive one of them dropping it.
func TestSetFileKeepsAnIncludeAnotherFileStillHas(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "typedef logic [7:0] bus_t;\n"}}
	})
	ix.SetFile("file:///a.sv", "`include \"defs.svh\"\nmodule a;\nendmodule\n")
	ix.SetFile("file:///b.sv", "`include \"defs.svh\"\nmodule b;\nendmodule\n")

	ix.SetFile("file:///a.sv", "module a;\nendmodule\n")

	if _, ok := ix.Lookup("bus_t"); !ok {
		t.Fatalf("bus_t was dropped even though b.sv still includes its header")
	}
}

func TestRemoveFileRetractsHeadersOnlyItReached(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "typedef logic [7:0] bus_t;\n"}}
	})
	ix.SetFile("file:///top.sv", "`include \"defs.svh\"\nmodule top;\nendmodule\n")

	cleared := ix.RemoveFile("file:///top.sv")

	if _, ok := ix.Lookup("bus_t"); ok {
		t.Fatalf("bus_t still resolves after its only includer was removed")
	}
	if !slices.Contains(cleared, "file:///defs.svh") || !slices.Contains(cleared, "file:///top.sv") {
		t.Fatalf("expected both URIs reported for republishing, got %v", cleared)
	}
}

// Which of two same-named declarations a single-answer query reports must
// not depend on the order the files happened to be indexed in -- the
// indexing worker pool runs SetFile across files nondeterministically, so
// scan order made hover's answer drift between restarts.
func TestHoverInfoPicksTheSameDeclarationRegardlessOfIndexOrder(t *testing.T) {
	const (
		aSrc   = "package pkg_a;\n  typedef logic [7:0] cfg_t;\nendpackage\n"
		bSrc   = "package pkg_b;\n  typedef logic [15:0] cfg_t;\nendpackage\n"
		useSrc = "module top;\n  cfg_t data;\nendmodule\n"
	)

	forward := NewIndex()
	forward.SetFile("file:///a.sv", aSrc)
	forward.SetFile("file:///b.sv", bSrc)
	forward.SetFile("file:///use.sv", useSrc)

	reverse := NewIndex()
	reverse.SetFile("file:///b.sv", bSrc)
	reverse.SetFile("file:///a.sv", aSrc)
	reverse.SetFile("file:///use.sv", useSrc)

	got1, ok1 := forward.Typedef("cfg_t")
	got2, ok2 := reverse.Typedef("cfg_t")
	if !ok1 || !ok2 {
		t.Fatalf("expected cfg_t to resolve in both orders (%v, %v)", ok1, ok2)
	}
	if got1.Line != got2.Line || got1.AliasType() != got2.AliasType() {
		t.Fatalf("index order changed the answer: %+v vs %+v", got1, got2)
	}
}

// An `include exposes the header's FILE scope, not what is nested inside a
// container in it. Resolving a package member by bare name here is a wrong
// answer that masks a real compile error.
func TestIncludeDoesNotExposeAPackagesMembersUnqualified(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{
			"types.svh": "package pkg_types;\n  typedef logic [7:0] addr_t;\nendpackage\n",
		}}
	})
	ix.SetFile("file:///top.sv", "`include \"types.svh\"\nmodule top;\n  addr_t sig;\nendmodule\n")

	if locs, ok := ix.FindDefinition("file:///top.sv", 2, 3, "addr_t", "", false); ok {
		t.Fatalf("a package member should not resolve by bare name through an include: %+v", locs)
	}
	// Qualified access to the same member must still work.
	if _, ok := ix.FindDefinition("file:///top.sv", 2, 3, "addr_t", "pkg_types", true); !ok {
		t.Fatalf("pkg_types::addr_t should still resolve")
	}
}

// A file-scope declaration in an included header stays reachable -- that is
// what an include is for, and the Parent filter must not break it.
func TestIncludeStillExposesFileScopeDeclarations(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "typedef logic [7:0] bus_t;\n"}}
	})
	ix.SetFile("file:///top.sv", "`include \"defs.svh\"\nmodule top;\n  bus_t data;\nendmodule\n")

	if _, ok := ix.FindDefinition("file:///top.sv", 2, 3, "bus_t", "", false); !ok {
		t.Fatalf("a file-scope typedef in an included header must still resolve")
	}
}

// "import pkg::*;" at file scope AND in the module header is a common
// belt-and-braces pattern; both resolve to the same declaration.
func TestDoubleWildcardImportResolvesToOneLocation(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", "package pkg;\n  typedef logic [7:0] bus_t;\nendpackage\n")
	ix.SetFile("file:///top.sv", "import pkg::*;\nmodule top;\n  import pkg::*;\n  bus_t data;\nendmodule\n")

	locs, ok := ix.FindDefinition("file:///top.sv", 3, 3, "bus_t", "", false)
	if !ok {
		t.Fatalf("bus_t did not resolve")
	}
	if len(locs) != 1 {
		t.Fatalf("expected one location, got %+v", locs)
	}
}

// preferGloballyLocked's filter is name + Kind + Prototype with no scope,
// so it must not offer an unrelated class's same-named method alongside
// (or instead of) the right one. UVM code defines build_phase in hundreds
// of classes.
func TestPrototypePreferenceDoesNotReachIntoAnUnrelatedClass(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "class comp_a;\n  extern function void build_phase();\nendclass\nfunction void comp_a::build_phase();\nendfunction\n")
	ix.SetFile("file:///b.sv", "class comp_b;\n  function void build_phase();\n  endfunction\nendclass\n")

	// Cursor on the extern prototype in comp_a: definition should prefer
	// the body, and must not offer comp_b's.
	locs, ok := ix.FindDefinition("file:///a.sv", 1, 23, "build_phase", "", false)
	if !ok {
		t.Fatalf("build_phase did not resolve")
	}
	for _, l := range locs {
		if l.URI == "file:///b.sv" {
			t.Fatalf("an unrelated class's method leaked in: %+v", locs)
		}
	}
}

func TestStructFieldLocationPointsAtTheFieldsOwnDeclaration(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///p.sv", "package pkg;\n  typedef struct packed {\n    logic [3:0] ckSideband;\n  } ty_bundle;\nendpackage\n")

	loc, ok := ix.StructFieldLocation("ty_bundle", "ckSideband")
	if !ok {
		t.Fatalf("expected the field to be locatable")
	}
	if loc.URI != "file:///p.sv" || loc.Line != 2 {
		t.Fatalf("unexpected location: %+v", loc)
	}
	if _, ok := ix.StructFieldLocation("ty_bundle", "nope"); ok {
		t.Fatalf("a non-member must not resolve")
	}
}

// pkgMemberFixture is one package member X plus every shape of same-named
// token the package-member reference filter must either drop or keep.
func pkgMemberFixture() *Index {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", "package pa;\n  localparam int X = 1;\n  localparam int Y = X + 1;\nendpackage\n")
	ix.SetFile("file:///other.sv", "package other;\n  localparam int X = 2;\nendpackage\n")
	// shadow: module port X and bare uses; named connection; member select.
	ix.SetFile("file:///shadow.sv", "module shadow #(parameter int X = 0) ();\n  localparam int Z = X;\nendmodule\n"+
		"module inst;\n  shadow #(.X(3)) u ();\n  initial a.X = 1;\nendmodule\n")
	// qualified uses of both packages, an importing module, and an
	// unresolvable bare use.
	ix.SetFile("file:///user.sv", "module user;\n  localparam int A = pa::X;\n  localparam int B = other::X;\nendmodule\n"+
		"module imp;\n  import pa::*;\n  localparam int C = X;\nendmodule\n"+
		"module bare;\n  localparam int D = X;\nendmodule\n")
	return ix
}

func pkgMemberLines(locs []Location) map[string][]int {
	out := map[string][]int{}
	for _, l := range locs {
		out[l.URI] = append(out[l.URI], l.Line)
	}
	return out
}

func TestScopedOccurrencesPackageMemberDropsProvablyUnrelated(t *testing.T) {
	ix := pkgMemberFixture()
	got := pkgMemberLines(ix.ScopedOccurrences("file:///pkg.sv", 1, 17, "X", "", false))

	if len(got["file:///other.sv"]) != 0 {
		t.Errorf("other package's X must be dropped, got %v", got["file:///other.sv"])
	}
	// shadow.sv: port X (line 0), its bare use (line 1), connection (line 4)
	// and member select (line 5) are all different symbols.
	if len(got["file:///shadow.sv"]) != 0 {
		t.Errorf("shadowed/connection/member-select X must be dropped, got %v", got["file:///shadow.sv"])
	}
	for _, l := range got["file:///user.sv"] {
		if l == 2 {
			t.Errorf("other::X must be dropped, got line %d", l)
		}
	}
}

func TestScopedOccurrencesPackageMemberKeepsPossibleReferences(t *testing.T) {
	ix := pkgMemberFixture()
	got := pkgMemberLines(ix.ScopedOccurrences("file:///pkg.sv", 1, 17, "X", "", false))

	if want := []int{1, 2}; len(got["file:///pkg.sv"]) != 2 || got["file:///pkg.sv"][0] != want[0] || got["file:///pkg.sv"][1] != want[1] {
		t.Errorf("declaration and in-package use must be kept, got %v", got["file:///pkg.sv"])
	}
	kept := map[int]bool{}
	for _, l := range got["file:///user.sv"] {
		kept[l] = true
	}
	for _, line := range []int{1, 6, 9} { // pa::X, imported bare X, unresolvable bare X
		if !kept[line] {
			t.Errorf("user.sv line %d must be kept, got %v", line, got["file:///user.sv"])
		}
	}
}

func TestOccurrencesInFilePackageMemberDropsShadowed(t *testing.T) {
	ix := pkgMemberFixture()
	if locs := ix.OccurrencesInFile("file:///shadow.sv", 1, 22, "X", "", false); len(locs) != 3 {
		// Cursor on the module's own port X resolves to the port, so this
		// stays module-scoped: port decl, its use, and the .X( connection.
		t.Errorf("expected module-scoped result, got %+v", locs)
	}
	locs := ix.OccurrencesInFile("file:///pkg.sv", 1, 17, "X", "", false)
	if len(locs) != 2 {
		t.Errorf("expected only the pkg.sv occurrences, got %+v", locs)
	}
}

func TestScopedOccurrencesPackageMemberNestedShadowing(t *testing.T) {
	ix := NewIndex()
	// Inside pa, both pa (the target) and class C (its own X) declare X:
	// the narrower scope decides, so only the use in pa's body is kept.
	ix.SetFile("file:///pkg.sv", "package pa;\n  localparam int X = 1;\n  localparam int Y = X;\n"+
		"  class C;\n    int X;\n    function int f();\n      return X;\n    endfunction\n  endclass\nendpackage\n")

	got := pkgMemberLines(ix.ScopedOccurrences("file:///pkg.sv", 1, 17, "X", "", false))["file:///pkg.sv"]
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("expected pkg.sv lines 1 and 2 only, got %v", got)
	}
}

func TestFunctionArgumentResolvesInsideBody(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module m;\n  logic a;\n  function int f(input int a);\n    return a;\n  endfunction\nendmodule\n")

	locs, ok := ix.FindDefinition("file:///a.sv", 3, 11, "a", "", false)
	if !ok || len(locs) != 1 || locs[0].Line != 2 {
		t.Fatalf("expected the argument on line 2, got %+v (ok=%v)", locs, ok)
	}
	d, ok := ix.HoverInfo("file:///a.sv", 3, 11, "a", "", false)
	if !ok || d.Kind != KindArgument {
		t.Fatalf("expected KindArgument hover, got %+v (ok=%v)", d, ok)
	}
}

func TestScopedOccurrencesArgumentRestrictedToSubprogram(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module m;\n  logic a;\n  assign a = 1;\n"+
		"  function int f(input int a);\n    return a;\n  endfunction\n"+
		"  task t(input int a);\n    $display(a);\n  endtask\nendmodule\n")
	ix.SetFile("file:///b.sv", "module n;\n  function int g(int a);\n    return a;\n  endfunction\nendmodule\n")

	got := pkgMemberLines(ix.ScopedOccurrences("file:///a.sv", 4, 11, "a", "", false))
	if len(got["file:///b.sv"]) != 0 {
		t.Errorf("another file's same-named argument must be excluded, got %v", got["file:///b.sv"])
	}
	if a := got["file:///a.sv"]; len(a) != 2 || a[0] != 3 || a[1] != 4 {
		t.Errorf("expected only f's argument and its use (lines 3, 4), got %v", a)
	}
}

func TestScopedOccurrencesArgumentKeepsNamedCallSites(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "package p;\n  function int f(int a);\n    return a;\n  endfunction\nendpackage\n")
	ix.SetFile("file:///b.sv", "module leaf(input logic a);\nendmodule\n"+
		"module top;\n  logic s;\n  leaf u (.a(s));\n  initial s = p::f(.a(1));\nendmodule\n")

	got := pkgMemberLines(ix.ScopedOccurrences("file:///a.sv", 2, 11, "a", "", false))
	// b.sv line 5 is the named call argument; line 4 is a port connection
	// and line 0 an unrelated port.
	if b := got["file:///b.sv"]; len(b) != 1 || b[0] != 5 {
		t.Errorf("expected only the named call site (b.sv line 5), got %v", b)
	}
}

func TestScopedOccurrencesPackageMemberDropsArgumentShadow(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", "package pa;\n  localparam int X = 1;\nendpackage\n")
	ix.SetFile("file:///m.sv", "module m;\n  import pa::*;\n  localparam int A = X;\n"+
		"  function int f(int X);\n    return X;\n  endfunction\nendmodule\n")

	got := pkgMemberLines(ix.ScopedOccurrences("file:///pkg.sv", 1, 17, "X", "", false))["file:///m.sv"]
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("expected only m.sv line 2 (the argument and its use are dropped), got %v", got)
	}
}

func TestPrototypeArgumentsNotIndexed(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "class C;\n  extern function void m(int a);\nendclass\n")
	for _, d := range ix.FileDeclarations("file:///a.sv") {
		if d.Kind == KindArgument {
			t.Fatalf("prototype argument indexed: %+v", d)
		}
	}
}

func TestScopedOccurrencesLocalParamExcludesChildOverrideName(t *testing.T) {
	ix := NewIndex()
	const uri = "file:///top.sv"
	ix.SetFile("file:///leaf.sv", "module leaf #(parameter P = 1)();\nendmodule\n")
	ix.SetFile(uri, "module top;\n  localparam P = 2;\n  leaf #(.P(P)) u();\nendmodule\n")

	locs := ix.ScopedOccurrences(uri, 1, 13, "P", "", false)

	seen := map[[2]int]bool{}
	for _, l := range locs {
		k := [2]int{l.Line, l.Character}
		if seen[k] {
			t.Fatalf("duplicate location %+v in %+v", l, locs)
		}
		seen[k] = true
		if l.Line == 2 && l.Character == 10 {
			t.Fatalf("child's .P override name attributed to top's P: %+v", locs)
		}
	}
	if !seen[[2]int{1, 13}] || !seen[[2]int{2, 12}] {
		t.Fatalf("expected declaration and (P) use, got %+v", locs)
	}
}

// fileScopeFixture is a file-scope typedef T plus every shape of same-named
// token the occurrence filter must either drop or keep for it.
func fileScopeFixture() *Index {
	ix := NewIndex()
	ix.SetFile("file:///defs.sv", "typedef logic [7:0] T;\n")
	ix.SetFile("file:///m1.sv", "module m1 #(parameter int T = 0) ();\n  localparam int Z = T;\nendmodule\n")
	ix.SetFile("file:///m2.sv", "module m2;\n  m1 #(.T(1)) u ();\n  initial a.T = 1;\n  localparam int B = other::T;\n  T x;\nendmodule\n")
	ix.SetFile("file:///other.sv", "package other;\n  localparam int T = 2;\nendpackage\n")
	ix.SetFile("file:///m3.sv", "module m3;\n  localparam int T = 3;\n  $unit::T y;\n  T z;\nendmodule\n")
	// A second file-scope T, as an `ifdef variant would be.
	ix.SetFile("file:///alt.sv", "typedef int T;\nmodule m4;\n  T w;\nendmodule\n")
	return ix
}

func TestScopedOccurrencesFileScopeDropsProvablyUnrelated(t *testing.T) {
	got := pkgMemberLines(fileScopeFixture().ScopedOccurrences("file:///defs.sv", 0, 20, "T", "", false))

	for _, uri := range []string{"file:///m1.sv", "file:///other.sv"} {
		if len(got[uri]) != 0 {
			t.Errorf("%s: shadowed/other-package T must be dropped, got %v", uri, got[uri])
		}
	}
	// m2.sv: .T( connection (1), a.T (2), other::T (3) dropped; bare T (4) kept.
	if m2 := got["file:///m2.sv"]; len(m2) != 1 || m2[0] != 4 {
		t.Errorf("m2.sv: expected only line 4, got %v", m2)
	}
	// m3.sv: local T (1) and its bare use (3) dropped; $unit::T (2) kept.
	if m3 := got["file:///m3.sv"]; len(m3) != 1 || m3[0] != 2 {
		t.Errorf("m3.sv: expected only the $unit::T on line 2, got %v", m3)
	}
}

func TestScopedOccurrencesFileScopeKeepsOtherFileScopeVariant(t *testing.T) {
	got := pkgMemberLines(fileScopeFixture().ScopedOccurrences("file:///defs.sv", 0, 20, "T", "", false))
	// Another file's file-scope T is never treated as shadowing: it may be
	// the same symbol under a different `ifdef.
	if alt := got["file:///alt.sv"]; len(alt) != 2 || alt[0] != 0 || alt[1] != 2 {
		t.Errorf("alt.sv: expected lines 0 and 2 kept, got %v", alt)
	}
	if d := got["file:///defs.sv"]; len(d) != 1 || d[0] != 0 {
		t.Errorf("defs.sv: expected the declaration kept, got %v", d)
	}
}

func TestScopedOccurrencesFileScopeKeepsPackageQualifiedViaInclude(t *testing.T) {
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver {
		return &stubResolver{files: map[string]string{"hdr.svh": "typedef int H;\n"}}
	})
	ix.SetFile("file:///pkg.sv", "package pkg;\n`include \"hdr.svh\"\nendpackage\n")
	ix.SetFile("file:///use.sv", "module u;\n  pkg::H a;\n  localparam int H = 1;\n  H b;\nendmodule\n")

	got := pkgMemberLines(ix.ScopedOccurrences("file:///hdr.svh", 0, 12, "H", "", false))
	// pkg::H reaches the header's file-scope H through the include; the
	// module-local H and its use are a different symbol.
	if u := got["file:///use.sv"]; len(u) != 1 || u[0] != 1 {
		t.Errorf("use.sv: expected only pkg::H on line 1, got %v", u)
	}
}

func TestOccurrencesInFileFileScopeDropsShadowed(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "typedef int T;\nmodule k #(parameter int T = 0) ();\nendmodule\nmodule j;\n  T v;\nendmodule\n")

	var lines []int
	for _, l := range ix.OccurrencesInFile("file:///a.sv", 0, 12, "T", "", false) {
		lines = append(lines, l.Line)
	}
	if len(lines) != 2 || lines[0] != 0 || lines[1] != 4 {
		t.Fatalf("expected lines 0 and 4 (k's parameter dropped), got %v", lines)
	}
}

func TestOccurrenceRecordsUnitQualifier(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module m;\n  $unit::T y;\nendmodule\n")
	occs := ix.occByName["T"]["file:///a.sv"]
	if len(occs) != 1 || occs[0].qualifier() != "$unit" {
		t.Fatalf("expected one T occurrence qualified by $unit, got %+v", occs)
	}
}

// The index stores an occurrence's receiver, qualifier and named-argument
// flag in one field (see occurrence), which is only lossless while the
// scanner never sets more than one of them on the same token.
func TestStoredOccurrenceKeepsReceiverQualifierAndNamedArg(t *testing.T) {
	src := "module top;\n" +
		"  assign x = st.field + a . b + pkg::member + $unit::T;\n" +
		"  leaf u0 (.clk(clk), .rst(r));\n" +
		"  initial f(.arg(1), .other(2));\n" +
		"endmodule\n"
	occs := occurrencesFromSVParseTokens(Lex(src))
	if len(occs) == 0 {
		t.Fatal("no occurrences scanned")
	}
	var receivers, qualifiers, namedArgs int
	for _, o := range occs {
		if o.Receiver != "" {
			receivers++
		}
		if o.Qualifier != "" {
			qualifiers++
		}
		if o.NamedArg {
			namedArgs++
		}
		set := 0
		for _, b := range []bool{o.Receiver != "", o.Qualifier != "", o.NamedArg} {
			if b {
				set++
			}
		}
		if set > 1 {
			t.Fatalf("%+v sets more than one of Receiver, Qualifier and NamedArg", o)
		}
		s := o.stored()
		if s.receiver() != o.Receiver || s.qualifier() != o.Qualifier || s.namedArg() != o.NamedArg ||
			int(s.line) != o.Line || int(s.character) != o.Character {
			t.Fatalf("stored form %+v lost information from %+v", s, o)
		}
	}
	if receivers == 0 || qualifiers == 0 || namedArgs == 0 {
		t.Fatalf("source doesn't exercise every kind: %d receivers, %d qualifiers, %d named args", receivers, qualifiers, namedArgs)
	}
}

// Rescanning a file drops exactly its own entries from each name's global
// list, in order, whether they sit at the tail (the file was indexed last)
// or between other files' entries.
func TestSetFileReplacesOnlyItsOwnByNameEntries(t *testing.T) {
	ix := NewIndex()
	twoX := "module a(input logic x);\n  logic x;\nendmodule\n"
	oneX := func(m string) string { return "module " + m + ";\n  logic x;\nendmodule\n" }
	uris := func() []string {
		locs, _ := ix.Lookup("x")
		var out []string
		for _, l := range locs {
			out = append(out, l.URI)
		}
		return out
	}

	ix.SetFile("file:///a.sv", twoX)
	ix.SetFile("file:///b.sv", oneX("b"))
	ix.SetFile("file:///c.sv", oneX("c"))
	want := []string{"file:///a.sv", "file:///a.sv", "file:///b.sv", "file:///c.sv"}
	if got := uris(); !slices.Equal(got, want) {
		t.Fatalf("after indexing: %v, want %v", got, want)
	}

	ix.SetFile("file:///a.sv", twoX) // entries ahead of other files': filtered
	want = []string{"file:///b.sv", "file:///c.sv", "file:///a.sv", "file:///a.sv"}
	if got := uris(); !slices.Equal(got, want) {
		t.Fatalf("after rescanning a.sv: %v, want %v", got, want)
	}

	ix.SetFile("file:///a.sv", oneX("a")) // entries at the tail: popped
	want = []string{"file:///b.sv", "file:///c.sv", "file:///a.sv"}
	if got := uris(); !slices.Equal(got, want) {
		t.Fatalf("after rescanning a.sv again: %v, want %v", got, want)
	}

	ix.SetFile("file:///b.sv", "module b;\nendmodule\n")
	ix.RemoveFile("file:///c.sv")
	ix.RemoveFile("file:///a.sv")
	if got := uris(); got != nil {
		t.Fatalf("x still declared in %v after every declaration was removed", got)
	}
}

func TestCompleteSymbolsCarriesSubprogramSignature(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", `function int add_nums(input int a, input int b);
  return a + b;
endfunction
task add_task(int x);
endtask
logic add_var;
`)

	got := map[string]Symbol{}
	for _, s := range mustCompleteSymbols(ix, "add_") {
		got[s.Name] = s
	}
	fn := got["add_nums"]
	if fn.ReturnType != "int" || len(fn.Args) != 2 || fn.Args[0].Name != "a" || fn.Args[1].Name != "b" {
		t.Fatalf("add_nums = %+v, want return type int and args a, b", fn)
	}
	task := got["add_task"]
	if task.ReturnType != "" || len(task.Args) != 1 || task.Args[0].Name != "x" {
		t.Fatalf("add_task = %+v, want no return type and arg x", task)
	}
	if v := got["add_var"]; v.ReturnType != "" || v.Args != nil {
		t.Fatalf("add_var = %+v, want no signature for a variable", v)
	}
}

func TestSnapshotIncluded(t *testing.T) {
	ix := NewIndex()
	for _, u := range []string{"a.sv", "b.svh", "c.svh", "x.svh", "y.svh", "lone.sv"} {
		ix.SetFile("file:///"+u, "module "+strings.TrimSuffix(strings.TrimSuffix(u, ".sv"), ".svh")+"; endmodule")
	}
	// a.sv includes b.svh, which includes c.svh (the set is transitive); x and
	// y include each other with no root.
	ix.recordDependencies("file:///a.sv", []string{"file:///b.svh", "file:///c.svh"})
	ix.recordDependencies("file:///b.svh", []string{"file:///c.svh"})
	ix.recordDependencies("file:///x.svh", []string{"file:///y.svh"})
	ix.recordDependencies("file:///y.svh", []string{"file:///x.svh"})
	got := ix.Snapshot().Included
	want := map[string][]string{"file:///b.svh": {"file:///a.sv"}, "file:///c.svh": {"file:///a.sv"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Included = %v, want %v", got, want)
	}
}

// classMemberLines returns the 0-based lines of the occurrences of the class
// member x queried at (line, char) of uri, per file.
func classMemberLines(ix *Index, uri string, line, char int) map[string][]int {
	return pkgMemberLines(ix.ScopedOccurrences(uri, line, char, "x", "", false))
}

const classBase = "class c;\n  int x;\n  function void set(int x);\n    this.x = x;\n  endfunction\nendclass\n"

// A class member is reached by "h.x", "this.x" and "C::x" (LRM 8.5, 8.11,
// 8.23), but not through a package, the compilation unit, a module port name
// or a local that hides it (LRM 23.3.2, 26.4, 23.9).
func TestScopedOccurrencesClassMemberDropsProvablyUnrelated(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///c.sv", classBase)
	ix.SetFile("file:///other.sv", "package p;\n  int x;\nendpackage\n"+
		"module leaf(input logic x);\n  assign x = 1'b0;\nendmodule\n"+
		"module top;\n  leaf u(.x(1'b0));\n  int y = p::x;\nendmodule\n")
	got := classMemberLines(ix, "file:///c.sv", 1, 6)
	// Kept: the declaration (1), the method's own argument is a different
	// symbol (2, 3 dropped by the argument shadow) and "this.x" (3, receiver).
	if c := got["file:///c.sv"]; len(c) != 2 || c[0] != 1 || c[1] != 3 {
		t.Errorf("class file: want the declaration and this.x (lines 1, 3), got %v", c)
	}
	// The package member, the module port, and the connection are not it.
	if o := got["file:///other.sv"]; len(o) != 0 {
		t.Errorf("unrelated x must be dropped, got %v", o)
	}
}

// "h.x", "C::x", "Derived::x" and "super.x" can denote the member and are kept
// (LRM 8.5, 8.13, 8.15, 8.23).
func TestScopedOccurrencesClassMemberKeepsPossibleReferences(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///c.sv", "class c;\n  static int x;\nendclass\nclass d extends c;\n  function void f();\n    x = 1;\n    super.x = 2;\n  endfunction\nendclass\n")
	ix.SetFile("file:///m.sv", "module m;\n  c h = new;\n  int x;\n  initial begin\n    h.x = 1;\n    c::x = 2;\n    d::x = 3;\n    h.arr[0].x = 4;\n  end\nendmodule\n")
	got := classMemberLines(ix, "file:///c.sv", 1, 13)
	if c := got["file:///c.sv"]; len(c) != 3 || c[0] != 1 || c[1] != 5 || c[2] != 6 {
		t.Errorf("subclass uses (inherited bare x, super.x) must stay, got %v", c)
	}
	// Lines 4 to 7 of m.sv: h.x, c::x, d::x and a select through an element.
	// The module's own "int x;" (line 2) is not a use of the member.
	m := got["file:///m.sv"]
	want := map[int]bool{4: true, 5: true, 6: true, 7: true}
	for _, l := range m {
		if !want[l] {
			t.Errorf("unexpected m.sv line %d", l)
		}
		delete(want, l)
	}
	if len(want) != 0 {
		t.Errorf("missed m.sv uses on lines %v, got %v", want, m)
	}
}

// Inside a subclass the inherited member is found before any enclosing
// declaration (LRM 8.13, 23.9), so an outer same-named declaration does not
// hide it. The same holds in an out-of-block method (LRM 8.24).
func TestScopedOccurrencesClassMemberKeepsInheritedUseUnderOuterDeclaration(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///c.sv", "class c;\n  int x;\n  extern function void m();\nendclass\n")
	ix.SetFile("file:///d.sv", "module w;\n  int x;\n  class d extends c;\n    function void f();\n      x = 1;\n    endfunction\n  endclass\nendmodule\n"+
		"function void c::m();\n  x = 2;\nendfunction\n")
	got := classMemberLines(ix, "file:///c.sv", 1, 6)
	if d := got["file:///d.sv"]; len(d) != 2 || d[0] != 4 || d[1] != 9 {
		t.Errorf("inherited x in d.f and the out-of-block c::m must stay (lines 4, 9), got %v", d)
	}
}

// A class that cannot derive from the target's, declaring its own x, hides
// nothing of it (LRM 8.5); a method there is not a use.
func TestScopedOccurrencesClassMemberDropsUnrelatedClass(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///c.sv", "class c;\n  int x;\nendclass\n")
	ix.SetFile("file:///k.sv", "class k;\n  int x;\n  function void f();\n    x = 1;\n  endfunction\nendclass\n")
	got := classMemberLines(ix, "file:///c.sv", 1, 6)
	if k := got["file:///k.sv"]; len(k) != 0 {
		t.Errorf("an unrelated class's x must be dropped, got %v", k)
	}
}

// A name in a randomize "with" block is looked up in the object's class first
// (LRM 18.7), so a local of the same name does not prove it is the local.
func TestScopedOccurrencesClassMemberKeepsNameInWithBlock(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///c.sv", "class c;\n  rand int x;\nendclass\n")
	ix.SetFile("file:///m.sv", "module m;\n  int x;\n  c h = new;\n  initial begin\n    void'(h.randomize() with { x > 0; });\n    x = 1;\n  end\nendmodule\n")
	got := classMemberLines(ix, "file:///c.sv", 1, 11)
	if m := got["file:///m.sv"]; len(m) != 1 || m[0] != 4 {
		t.Errorf("only the name in the with block (line 4) may be the member, got %v", m)
	}
}

// A parameterized class scope, "C#(8)::x", is a class qualifier (LRM 8.25),
// and "$unit::x" is not one (LRM 3.12.1).
func TestScopedOccurrencesClassMemberParameterizedScope(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///c.sv", "class c #(int W = 1);\n  static int x;\nendclass\n")
	ix.SetFile("file:///m.sv", "module m;\n  int x;\n  initial begin\n    c#(8)::x = 1;\n    $unit::x = 2;\n  end\nendmodule\n")
	got := classMemberLines(ix, "file:///c.sv", 1, 13)
	if m := got["file:///m.sv"]; len(m) != 1 || m[0] != 3 {
		t.Errorf("only c#(8)::x (line 3) may be the member, got %v", m)
	}
}

// A class parameter is named by "C#(.P(1))" (LRM 8.25), which the index also
// records as a named connection, so it is kept for a parameter target.
func TestScopedOccurrencesClassParameterKeepsNamedOverride(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///c.sv", "class c #(int P = 1);\nendclass\n")
	ix.SetFile("file:///m.sv", "module m;\n  c #(.P(4)) h;\nendmodule\n")
	got := pkgMemberLines(ix.ScopedOccurrences("file:///c.sv", 0, 14, "P", "", false))
	if m := got["file:///m.sv"]; len(m) != 1 {
		t.Errorf("the override name must stay, got %v", m)
	}
}

// A local declared in a function or task body is visible only in that
// subprogram (LRM 6.21, 13.3, 23.9), so its references are the uses inside it.
func TestScopedOccurrencesSubprogramLocalRestrictedToSubprogram(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module m;\n  logic tmp;\n  assign tmp = 1;\n"+
		"  function int f();\n    int tmp;\n    tmp = 2;\n    return tmp;\n  endfunction\n"+
		"  task t();\n    int tmp;\n    tmp = 3;\n  endtask\nendmodule\n")
	ix.SetFile("file:///b.sv", "module n;\n  function int g();\n    int tmp;\n    return tmp;\n  endfunction\nendmodule\n")

	got := pkgMemberLines(ix.ScopedOccurrences("file:///a.sv", 5, 5, "tmp", "", false))
	if a := got["file:///a.sv"]; len(a) != 3 || a[0] != 4 || a[1] != 5 || a[2] != 6 {
		t.Errorf("expected only f's local and its uses (lines 4 to 6), got %v", a)
	}
	if len(got["file:///b.sv"]) != 0 {
		t.Errorf("another file's same-named local must be excluded, got %v", got["file:///b.sv"])
	}
	// The module's own tmp is unaffected: it has no use inside f or t.
	mod := pkgMemberLines(ix.ScopedOccurrences("file:///a.sv", 1, 8, "tmp", "", false))
	for _, l := range mod["file:///a.sv"] {
		if l >= 3 {
			t.Errorf("module tmp must not include subprogram locals, got line %d", l)
		}
	}
}

// A local hides a wildcard-imported package name (LRM 26.3, 23.9), so its uses
// are not references to the package member.
func TestScopedOccurrencesPackageMemberDropsSubprogramLocalShadow(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", "package pa;\n  localparam int X = 1;\nendpackage\n")
	ix.SetFile("file:///m.sv", "module m;\n  import pa::*;\n  localparam int A = X;\n"+
		"  function int f();\n    int X;\n    X = 2;\n    return X;\n  endfunction\nendmodule\n")

	got := pkgMemberLines(ix.ScopedOccurrences("file:///pkg.sv", 1, 17, "X", "", false))
	if m := got["file:///m.sv"]; len(m) != 1 || m[0] != 2 {
		t.Errorf("only the use on line 2 reaches pa::X, got %v", m)
	}
}

// A non-ANSI argument is declared in the subprogram's own scope (LRM 13.3).
func TestNonANSIArgumentResolvesInsideBody(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module m;\n  logic a;\n  function int g;\n    input int a;\n    return a;\n  endfunction\nendmodule\n")
	locs, ok := ix.FindDefinition("file:///a.sv", 4, 11, "a", "", false)
	if !ok || len(locs) != 1 || locs[0].Line != 3 {
		t.Fatalf("expected the argument on line 3, got %+v (ok=%v)", locs, ok)
	}
}

// A prototype has no body, so it declares no locals.
func TestPrototypeHasNoLocals(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "class c;\n  extern function int f(int a);\nendclass\n")
	for _, d := range ix.FileDeclarations("file:///a.sv") {
		if d.Kind == KindVariable {
			t.Errorf("unexpected local %+v", d)
		}
	}
}

// A use inside a subprogram before its local of the same name is declared is
// not provably the local (LRM 23.9), so the module's references keep it.
func TestScopedOccurrencesKeepsUseBeforeSubprogramLocal(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///a.sv", "module m;\n  logic v;\n  function int f();\n    v = 1;\n    int v;\n    return v;\n  endfunction\nendmodule\n")
	got := pkgMemberLines(ix.ScopedOccurrences("file:///a.sv", 1, 8, "v", "", false))
	a := got["file:///a.sv"]
	if len(a) != 2 || a[0] != 1 || a[1] != 3 {
		t.Errorf("expected the declaration and the use before the local (lines 1, 3), got %v", a)
	}
}

// The package member's references that must stay (LRM 26.3, 26.4, 23.9), and
// the shadow cases that must go.
func TestScopedOccurrencesPackageMemberLRMCases(t *testing.T) {
	ix := NewIndex()
	ix.SetFile("file:///pkg.sv", "package pa;\n  localparam int X = 1;\n  function int g();\n    return X;\n  endfunction\nendpackage\n")
	// Module-local parameter hides a wildcard import (LRM 26.3): dropped.
	ix.SetFile("file:///hide.sv", "module hide;\n  import pa::*;\n  localparam int X = 2;\n  localparam int A = X;\nendmodule\n")
	// An explicit import names the member (LRM 26.3): kept.
	ix.SetFile("file:///explicit.sv", "module explicit;\n  import pa::X;\n  localparam int B = X;\nendmodule\n")
	// A port X hides the import, but the qualified use still reaches the member (LRM 26.4).
	ix.SetFile("file:///both.sv", "module both(input int X);\n  import pa::*;\n  localparam int C = pa::X;\n  localparam int D = X;\nendmodule\n")
	// A file reaching the package only through `include has no local X: kept.
	ix.SetFile("file:///inc.sv", "`include \"pkg.sv\"\nmodule inc;\n  localparam int E = X;\nendmodule\n")

	got := pkgMemberLines(ix.ScopedOccurrences("file:///pkg.sv", 1, 17, "X", "", false))
	if p := got["file:///pkg.sv"]; len(p) != 2 || p[0] != 1 || p[1] != 3 {
		t.Errorf("use inside a package function must stay (lines 1, 3), got %v", p)
	}
	if h := got["file:///hide.sv"]; len(h) != 0 {
		t.Errorf("a local hiding the wildcard import must be dropped, got %v", h)
	}
	if e := got["file:///explicit.sv"]; len(e) != 2 {
		t.Errorf("explicit import and its use must stay, got %v", e)
	}
	if b := got["file:///both.sv"]; len(b) != 1 || b[0] != 2 {
		t.Errorf("only pa::X (line 2) reaches the member, got %v", b)
	}
	if i := got["file:///inc.sv"]; len(i) != 1 {
		t.Errorf("an unresolved bare use must stay, got %v", i)
	}
}

// A reference file is scanned under its own macros, so its conditional code
// follows its own build, and the design's files keep theirs (LRM 22.6).
func TestReferenceFileUsesItsOwnMacros(t *testing.T) {
	ix := NewIndex()
	ix.SetInitialMacros(map[string]string{"ASIC": ""})
	ix.SetFileScope("file:///fpga.sv", FileScope{Macros: map[string]string{"PROTOTYPE": ""}, Reference: true})
	src := "`ifdef PROTOTYPE\ninterface only_fpga; endinterface\n`endif\n`ifdef ASIC\nmodule only_asic; endmodule\n`endif\n"
	ix.SetFile("file:///fpga.sv", src)
	ix.SetFile("file:///design.sv", src)

	if got := ix.FileDeclarations("file:///fpga.sv"); len(got) != 1 || got[0].Name != "only_fpga" {
		t.Errorf("the reference file sees PROTOTYPE and not ASIC, got %+v", got)
	}
	if got := ix.FileDeclarations("file:///design.sv"); len(got) != 1 || got[0].Name != "only_asic" {
		t.Errorf("the design file keeps its own macros, got %+v", got)
	}
	// A rescan keeps the scope.
	ix.SetFile("file:///fpga.sv", src)
	if got := ix.FileDeclarations("file:///fpga.sv"); len(got) != 1 || got[0].Name != "only_fpga" {
		t.Errorf("a rescan must keep the file's macros, got %+v", got)
	}
}

// The semantic model and everything built on a Snapshot never see a reference
// file, and changing one does not look like a change to the design.
func TestSnapshotOmitsReferenceFiles(t *testing.T) {
	ix := NewIndex()
	ix.SetFileScope("file:///ref.sv", FileScope{Reference: true})
	ix.SetFile("file:///design.sv", "module m; endmodule\n")
	gen := ix.ASTGeneration()
	ix.SetFile("file:///ref.sv", "module r; endmodule\n")

	snap := ix.Snapshot()
	if len(snap.Files) != 1 || snap.Files[0].Path != "file:///design.sv" {
		t.Errorf("got %d files, want only the design's", len(snap.Files))
	}
	if ix.ASTGeneration() != gen {
		t.Errorf("a reference file changed the AST generation")
	}
	if !ix.IsReference("file:///ref.sv") || ix.IsReference("file:///design.sv") {
		t.Errorf("IsReference is wrong")
	}
}

// A name declared only in a reference file resolves, and the design's own
// declaration wins where both exist (the "in_Fpga" shape).
func TestReferenceFileFillsGapsOnly(t *testing.T) {
	ix := NewIndex()
	ix.SetFileScope("file:///fpga/in_Fpga.sv", FileScope{Reference: true})
	ix.SetFileScope("file:///fpga/shared.sv", FileScope{Reference: true})
	ix.SetFile("file:///fpga/in_Fpga.sv", "interface in_Fpga;\nendinterface\n")
	ix.SetFile("file:///fpga/shared.sv", "module shared;\nendmodule\n")
	ix.SetFile("file:///asic/shared.sv", "module shared;\nendmodule\n")
	ix.SetFile("file:///asic/top.sv", "module top(\n  in_Fpga uin_Fpga,\n  input logic a);\n  shared u();\nendmodule\n")

	locs, ok := ix.FindDefinition("file:///asic/top.sv", 1, 4, "in_Fpga", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///fpga/in_Fpga.sv" {
		t.Fatalf("in_Fpga must resolve to the reference file, got %+v (ok=%v)", locs, ok)
	}
	locs, ok = ix.FindDefinition("file:///asic/top.sv", 3, 3, "shared", "", false)
	if !ok || len(locs) != 1 || locs[0].URI != "file:///asic/shared.sv" {
		t.Fatalf("the design's shared must win, got %+v (ok=%v)", locs, ok)
	}
}

// A header only a reference file includes is not "included" on the design's
// account, so the design's own copy of the model is unaffected.
func TestIncludedIgnoresReferenceIncluders(t *testing.T) {
	ix := NewIndex()
	factory := func() IncludeResolver {
		return &stubResolver{files: map[string]string{"defs.svh": "typedef int t;\n"}}
	}
	ix.SetFileScope("file:///ref.sv", FileScope{Reference: true, IncludeFactory: factory})
	ix.SetFile("file:///ref.sv", "`include \"defs.svh\"\nmodule r; endmodule\n")
	ix.SetFile("file:///defs.svh", "typedef int t;\n")
	if got := ix.Snapshot().Included["file:///defs.svh"]; len(got) != 0 {
		t.Errorf("a reference includer does not hold the header's text for the design, got %v", got)
	}
}

// A scan hook sees the scans of the index it was set on only: a test pauses or
// counts scans with it, while servers of earlier tests may still scan files.
func TestAfterScanHookIsOneIndexs(t *testing.T) {
	hooked, other := NewIndex(), NewIndex()
	var scanned []string
	hooked.SetAfterScanHook(func(uri string) { scanned = append(scanned, uri) })
	other.SetFile("file:///other.sv", "module other;\nendmodule\n")
	hooked.SetFile("file:///own.sv", "module own;\nendmodule\n")
	if want := []string{"file:///own.sv"}; !slices.Equal(scanned, want) {
		t.Errorf("the hook was called for %q, want %q", scanned, want)
	}
}

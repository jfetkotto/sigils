package lspserver

import (
	"fmt"
	"strings"
	"testing"

	protocol "github.com/tliron/glsp/protocol_3_16"
)

func TestTextDocumentHoverModule(t *testing.T) {
	s := newTestServer()
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: "file:///leaf.sv", LanguageID: "systemverilog", Version: 1,
			Text: "module leaf(input logic clk, input logic rst_n);\nendmodule\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	topText := "module top;\n  leaf u_leaf();\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///top.sv", LanguageID: "systemverilog", Version: 1, Text: topText},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///top.sv"},
			Position:     protocol.Position{Line: 1, Character: 3},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result")
	}
	content, ok := hover.Contents.(protocol.MarkupContent)
	if !ok || content.Kind != protocol.MarkupKindMarkdown {
		t.Fatalf("expected MarkupContent (markdown), got %#v", hover.Contents)
	}
	want := "module leaf(\n  input logic clk,\n  input logic rst_n\n)"
	if !strings.Contains(content.Value, want) {
		t.Fatalf("expected hover text to describe leaf's ports, got %q", content.Value)
	}
}

func TestTextDocumentHoverInstanceNameFromUsageSite(t *testing.T) {
	s := newTestServer()
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: "file:///leaf.sv", LanguageID: "systemverilog", Version: 1,
			Text: "module leaf;\nendmodule\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	topText := "module top;\n  leaf u_leaf();\n  logic x;\n  assign x = u_leaf.y;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///top.sv", LanguageID: "systemverilog", Version: 1, Text: topText},
	}); err != nil {
		t.Fatal(err)
	}

	// Line 3 ("  assign x = u_leaf.y;") is a usage site, not the
	// declaration itself (line 1) -- hover must resolve back to the
	// instance's own Declaration and show it's an instance of leaf.
	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///top.sv"},
			Position:     protocol.Position{Line: 3, Character: 15},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result for u_leaf at its usage site")
	}
	content, ok := hover.Contents.(protocol.MarkupContent)
	if !ok || !strings.Contains(content.Value, "leaf u_leaf") {
		t.Fatalf("expected hover text to show u_leaf as an instance of leaf, got %#v", hover.Contents)
	}
}

func TestTextDocumentHoverModuleTruncatesPortListBeyondTen(t *testing.T) {
	s := newTestServer()
	var ports strings.Builder
	for i := range 12 {
		if i > 0 {
			ports.WriteString(", ")
		}
		fmt.Fprintf(&ports, "input logic p%d", i)
	}
	src := fmt.Sprintf("module leaf(%s);\nendmodule\n", ports.String())
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///leaf.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	topText := "module top;\n  leaf u_leaf();\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///top.sv", LanguageID: "systemverilog", Version: 1, Text: topText},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///top.sv"},
			Position:     protocol.Position{Line: 1, Character: 3},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)

	for i := range 10 {
		name := fmt.Sprintf("p%d", i)
		if !strings.Contains(content.Value, name) {
			t.Fatalf("expected hover text to include port %q (within the first 10), got %q", name, content.Value)
		}
	}
	if !strings.Contains(content.Value, "...") {
		t.Fatalf("expected hover text to indicate truncation with \"...\", got %q", content.Value)
	}
	for _, name := range []string{"p10", "p11"} {
		if strings.Contains(content.Value, name) {
			t.Fatalf("expected hover text NOT to include port %q (beyond the 10-port cap), got %q", name, content.Value)
		}
	}
}

func TestTextDocumentHoverModuleNoPorts(t *testing.T) {
	s := newTestServer()
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///top.sv", LanguageID: "systemverilog", Version: 1, Text: "module top;\nendmodule\n"},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///top.sv"},
			Position:     protocol.Position{Line: 0, Character: 8},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "module top()") {
		t.Fatalf("expected hover text to show an empty port list, got %q", content.Value)
	}
}

func TestTextDocumentHoverPrototype(t *testing.T) {
	s := newTestServer()
	src := `class foo;
  extern function void bar();
  function void caller();
    bar();
  endfunction
endclass
`
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 3, Character: 5},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "extern function void bar") {
		t.Fatalf("expected hover text to mention \"extern function void bar\", got %q", content.Value)
	}
}

func TestTextDocumentHoverFunctionShowsArgs(t *testing.T) {
	s := newTestServer()
	src := "module top;\n  function automatic int add(int a, int b);\n    return a + b;\n  endfunction\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 1, Character: 25},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result")
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "function int add(int a, int b)") {
		t.Fatalf("expected hover text to show add's return type and argument types, got %q", content.Value)
	}
}

func TestTextDocumentHoverFunctionImplicitReturnType(t *testing.T) {
	s := newTestServer()
	src := "module top;\n  function foo(int a);\n  endfunction\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 1, Character: 13},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "function foo(int a)") {
		t.Fatalf("expected hover text to omit a return type for an implicit-return function, got %q", content.Value)
	}
}

func TestTextDocumentHoverTaskNoReturnType(t *testing.T) {
	s := newTestServer()
	src := "module top;\n  task foo(int a);\n  endtask\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 1, Character: 8},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "task foo(int a)") {
		t.Fatalf("expected hover text to show the task with no return type, got %q", content.Value)
	}
}

func TestTextDocumentHoverPortShowsDirectionAndType(t *testing.T) {
	s := newTestServer()
	src := "module leaf(input logic clk, output logic [7:0] data);\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///leaf.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///leaf.sv"},
			Position:     protocol.Position{Line: 0, Character: protocol.UInteger(strings.Index(src, "data"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "output logic [7:0] data") {
		t.Fatalf("expected hover text to show data's direction and type, got %q", content.Value)
	}
}

func TestTextDocumentHoverPortReferenceInsideModuleBody(t *testing.T) {
	s := newTestServer()
	src := "module leaf(input logic clk, output logic q);\n  assign q = clk;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///leaf.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	bodyLine := "  assign q = clk;"

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///leaf.sv"},
			Position:     protocol.Position{Line: 1, Character: protocol.UInteger(strings.Index(bodyLine, "clk"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "input logic clk") {
		t.Fatalf("expected hover text (on a body reference to clk, not its port-list declaration) to show its direction and type, got %q", content.Value)
	}
}

func TestTextDocumentHoverVariableShowsTypeAndExpandsStruct(t *testing.T) {
	s := newTestServer()
	src := "typedef struct packed {\n  logic [3:0] addr;\n  logic [7:0] data;\n} bus_t;\n" +
		"module top;\n  bus_t link;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	line := "  bus_t link;"

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 5, Character: protocol.UInteger(strings.Index(line, "link"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result")
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "bus_t link") {
		t.Fatalf("expected hover text to show link's own declared type, got %q", content.Value)
	}
	want := "typedef struct packed {\n  logic [3:0] addr;\n  logic [7:0] data;\n} bus_t"
	if !strings.Contains(content.Value, want) {
		t.Fatalf("expected hover text to also expand what bus_t contains, got %q", content.Value)
	}
}

func TestTextDocumentHoverPlainVariableShowsTypeNoExpansion(t *testing.T) {
	s := newTestServer()
	src := "module top;\n  logic [7:0] data;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	line := "  logic [7:0] data;"

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 1, Character: protocol.UInteger(strings.Index(line, "data"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if declarationPart(content.Value) != "```systemverilog\nlogic [7:0] data\n```" {
		t.Fatalf("expected a plain (non-struct) variable's hover to show only its own type with no expansion, got %q", content.Value)
	}
}

func TestTextDocumentHoverStructFieldResolvesThroughReceiverType(t *testing.T) {
	// The shadowing local "addr" deliberately has a DIFFERENT type
	// (int) than the struct's own "addr" field (logic [3:0]) --
	// distinguishing genuine struct-field resolution from a hover that
	// merely fell through to a same-named declaration elsewhere in scope
	// by coincidence, the exact gap this test guards against.
	s := newTestServer()
	src := "typedef struct packed {\n  logic [3:0] addr;\n  logic [7:0] data;\n} bus_t;\n" +
		"module top;\n  bus_t link;\n  int addr;\n  assign addr = link.addr;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	line := "  assign addr = link.addr;"
	fieldChar := strings.LastIndex(line, "addr") // the "addr" after "link."

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 7, Character: protocol.UInteger(fieldChar)},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result")
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if declarationPart(content.Value) != "```systemverilog\nlogic [3:0] addr\n```" {
		t.Fatalf("expected hover on \"link.addr\" to resolve to bus_t's own addr field, got %q", content.Value)
	}
}

func TestTextDocumentHoverPlainShadowedNameStillResolvesToLocalDeclaration(t *testing.T) {
	// The other half of the coincidence check: the LHS "addr" (not
	// preceded by a dot) must still resolve to the local variable, not be
	// accidentally swallowed by the new struct-field path.
	s := newTestServer()
	src := "typedef struct packed {\n  logic [3:0] addr;\n} bus_t;\n" +
		"module top;\n  bus_t link;\n  int addr;\n  assign addr = link.addr;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	line := "  assign addr = link.addr;"
	lhsChar := strings.Index(line, "addr")

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 6, Character: protocol.UInteger(lhsChar)},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if declarationPart(content.Value) != "```systemverilog\nint addr\n```" {
		t.Fatalf("expected the plain (non-dotted) \"addr\" to still resolve to the local int variable, got %q", content.Value)
	}
}

func TestTextDocumentHoverStructFieldFallsBackWhenReceiverIsNotAStruct(t *testing.T) {
	s := newTestServer()
	// "sig.other" isn't meaningful SV (sig is a plain logic, not a
	// struct/union) -- WordAt/DotReceiverAt work on raw text, so this
	// still reaches structFieldHover, which must recognize sig's type
	// ("logic") doesn't resolve via StructFields and fall through to
	// ordinary word resolution for "other" (a real declaration elsewhere
	// in the same module) rather than returning no hover at all.
	src := "module top;\n  logic sig;\n  logic other;\n  assign sig = sig.other;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	line := "  assign sig = sig.other;"
	fieldChar := strings.LastIndex(line, "other")

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 3, Character: protocol.UInteger(fieldChar)},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result")
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "logic other") {
		t.Fatalf("expected \"sig.other\" to fall through to ordinary hover on \"other\", got %q", content.Value)
	}
}

func TestTextDocumentHoverInterfaceMemberResolvesThroughReceiverType(t *testing.T) {
	// Same shape as TestTextDocumentHoverStructFieldResolvesThroughReceiverType,
	// except the receiver's declared type is an interface, not a struct
	// typedef -- the exact gap interface-instance-member-access-unresolvable.md
	// reports.
	s := newTestServer()
	src := "interface in_bus;\n  logic [31:0] hAddr;\n  modport mo_master (output hAddr);\nendinterface\n" +
		"module top (\n  in_bus.mo_master uin_Bus\n);\n  logic [31:0] tmp;\n  assign tmp = uin_Bus.hAddr;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	line := "  assign tmp = uin_Bus.hAddr;"
	fieldChar := strings.LastIndex(line, "hAddr")

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 8, Character: protocol.UInteger(fieldChar)},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result")
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if declarationPart(content.Value) != "```systemverilog\nlogic [31:0] hAddr\n```" {
		t.Fatalf("expected hover on \"uin_Bus.hAddr\" to resolve to in_bus's own hAddr signal, got %q", content.Value)
	}
}

func TestTextDocumentHoverModportResolvesThroughReceiverInterface(t *testing.T) {
	s := newTestServer()
	src := "interface in_Apb;\n  logic apbPSel;\n  modport mo_slave (input apbPSel);\nendinterface\n" +
		"module leaf (\n  in_Apb.mo_slave uin_Apb\n);\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	line := "  in_Apb.mo_slave uin_Apb"
	modportChar := strings.Index(line, "mo_slave")

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 5, Character: protocol.UInteger(modportChar)},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result")
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if content.Value != "```systemverilog\nmodport mo_slave (input apbPSel)\n```" {
		t.Fatalf("expected hover on the modport qualifier to show its port list, got %q", content.Value)
	}
}

func TestTextDocumentHoverModportFallsBackWhenReceiverIsNotAnInterface(t *testing.T) {
	s := newTestServer()
	// "sig.mo_slave" isn't meaningful SV (sig is a plain logic, not an
	// interface) -- WordAt/DotReceiverAt work on raw text, so this still
	// reaches modportHover, which must recognize sig isn't KindInterface
	// and fall through. Unlike the struct-field fallback case, a bare
	// "mo_slave" has no other legitimate declaration shape to fall back
	// TO here (a modport is never globally referenceable), so the correct
	// end result is no hover at all, not a wrong one.
	src := "module top;\n  logic sig;\n  assign sig = sig.mo_slave;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	line := "  assign sig = sig.mo_slave;"
	fieldChar := strings.LastIndex(line, "mo_slave")

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 2, Character: protocol.UInteger(fieldChar)},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover != nil {
		t.Fatalf("expected no hover result, got %+v", hover)
	}
}

func TestTextDocumentHoverParameterOverrideShowsTypeAndDefault(t *testing.T) {
	s := newTestServer()
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: "file:///leaf.sv", LanguageID: "systemverilog", Version: 1,
			Text: "module leaf #(parameter int WIDTH = 8) ();\nendmodule\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	topText := "module top;\n  leaf #(\n    .WIDTH(16)\n  ) u_leaf (\n  );\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///top.sv", LanguageID: "systemverilog", Version: 1, Text: topText},
	}); err != nil {
		t.Fatal(err)
	}
	overrideLine := "    .WIDTH(16)"

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///top.sv"},
			Position:     protocol.Position{Line: 2, Character: protocol.UInteger(strings.Index(overrideLine, "WIDTH"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result")
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "parameter int WIDTH = 8") {
		t.Fatalf("expected hover on the .WIDTH( override to show leaf's own WIDTH default, got %q", content.Value)
	}
}

func TestTextDocumentHoverBodyLevelParameterShowsTypeAndDefault(t *testing.T) {
	s := newTestServer()
	src := "module top;\n  parameter int WIDTH = 8;\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	line := "  parameter int WIDTH = 8;"

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 1, Character: protocol.UInteger(strings.Index(line, "WIDTH"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "parameter int WIDTH = 8") {
		t.Fatalf("expected hover on a body-level parameter to show its type and default, got %q", content.Value)
	}
}

func TestTextDocumentHoverNamedPortConnectionResolvesToTargetPort(t *testing.T) {
	s := newTestServer()
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: "file:///leaf.sv", LanguageID: "systemverilog", Version: 1,
			Text: "module leaf(input logic clk, output logic [7:0] data);\nendmodule\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	topText := "module top;\n  leaf u_leaf (\n    .clk(sig),\n    .data(bus)\n  );\nendmodule\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///top.sv", LanguageID: "systemverilog", Version: 1, Text: topText},
	}); err != nil {
		t.Fatal(err)
	}
	connectionLine := "    .clk(sig),"

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///top.sv"},
			Position:     protocol.Position{Line: 2, Character: protocol.UInteger(strings.Index(connectionLine, "clk"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result")
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "input logic clk") {
		t.Fatalf("expected hover on the .clk( connection to show leaf's clk port, got %q", content.Value)
	}
}

func TestTextDocumentHoverTypedefAlias(t *testing.T) {
	s := newTestServer()
	src := "typedef logic [7:0] byte_t;\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 0, Character: protocol.UInteger(strings.Index(src, "byte_t"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "typedef logic [7:0] byte_t") {
		t.Fatalf("expected hover text to show the aliased type, got %q", content.Value)
	}
}

func TestTextDocumentHoverTypedefEnum(t *testing.T) {
	s := newTestServer()
	src := "typedef enum {S_FOO, S_BAR, S_BAZ} en_States;\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 0, Character: protocol.UInteger(strings.Index(src, "en_States"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	want := "typedef enum {\n  S_FOO = 0,\n  S_BAR = 1,\n  S_BAZ = 2\n} en_States"
	if !strings.Contains(content.Value, want) {
		t.Fatalf("expected hover text to show computed enum values, got %q", content.Value)
	}
}

func TestTextDocumentHoverTypedefEnumTruncatesBeyondTen(t *testing.T) {
	s := newTestServer()
	var members strings.Builder
	for i := range 12 {
		if i > 0 {
			members.WriteString(", ")
		}
		fmt.Fprintf(&members, "M%d", i)
	}
	src := fmt.Sprintf("typedef enum {%s} big_t;\n", members.String())
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 0, Character: protocol.UInteger(strings.Index(src, "big_t"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	for i := range 10 {
		name := fmt.Sprintf("M%d = %d", i, i)
		if !strings.Contains(content.Value, name) {
			t.Fatalf("expected hover text to include member %q (within the first 10), got %q", name, content.Value)
		}
	}
	if !strings.Contains(content.Value, "...") {
		t.Fatalf("expected hover text to indicate truncation with \"...\", got %q", content.Value)
	}
	for _, name := range []string{"M10", "M11"} {
		if strings.Contains(content.Value, name) {
			t.Fatalf("expected hover text NOT to include member %q (beyond the 10-member cap), got %q", name, content.Value)
		}
	}
}

func TestTextDocumentHoverTypedefStruct(t *testing.T) {
	s := newTestServer()
	src := "typedef struct packed {\n  logic [7:0] data;\n  logic valid;\n} pkt_t;\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}
	lastLine := "} pkt_t;"

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 3, Character: protocol.UInteger(strings.Index(lastLine, "pkt_t"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	want := "typedef struct packed {\n  logic [7:0] data;\n  logic valid;\n} pkt_t"
	if !strings.Contains(content.Value, want) {
		t.Fatalf("expected hover text to show struct fields, got %q", content.Value)
	}
}

func TestTextDocumentHoverEnumMemberShowsComputedValue(t *testing.T) {
	s := newTestServer()
	src := "typedef enum {S_FOO, S_BAR, S_BAZ} en_States;\n"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: src},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 0, Character: protocol.UInteger(strings.Index(src, "S_BAR"))},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	content, _ := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "S_BAR = 1  // en_States") {
		t.Fatalf("expected hover text to show S_BAR's computed value and enclosing enum, got %q", content.Value)
	}
}

func TestTextDocumentHoverNoMatchReturnsNil(t *testing.T) {
	s := newTestServer()
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: "module a;\nendmodule\n"},
	}); err != nil {
		t.Fatal(err)
	}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///a.sv"},
			Position:     protocol.Position{Line: 0, Character: 0}, // "module" keyword, not a name
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover != nil {
		t.Fatalf("expected a nil hover, got %+v", hover)
	}
}

func TestTextDocumentDocumentHighlight(t *testing.T) {
	s := newTestServer()
	uri := "file:///top.sv"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: uri, LanguageID: "systemverilog", Version: 1,
			Text: "module top;\n  leaf u_leaf ();\n  leaf u_leaf2 ();\nendmodule\n",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Cursor on "leaf" on line 1.
	highlights, err := s.TextDocumentDocumentHighlight(nil, &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     protocol.Position{Line: 1, Character: 3},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentDocumentHighlight: %v", err)
	}
	if len(highlights) != 2 {
		t.Fatalf("expected 2 highlights, got %+v", highlights)
	}
}

func TestTextDocumentDocumentHighlightNoWordReturnsNil(t *testing.T) {
	s := newTestServer()
	uri := "file:///a.sv"
	// Three spaces between "module" and "a" so a cursor in the middle one
	// isn't touching either identifier on either side.
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: "systemverilog", Version: 1, Text: "module   a; endmodule"},
	}); err != nil {
		t.Fatal(err)
	}

	highlights, err := s.TextDocumentDocumentHighlight(nil, &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     protocol.Position{Line: 0, Character: 7},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentDocumentHighlight: %v", err)
	}
	if highlights != nil {
		t.Fatalf("expected nil highlights, got %+v", highlights)
	}
}

// A file-scope prototype -- a DPI import, say -- has no enclosing container,
// so it can only ever resolve by the cursor landing inside the declaration's
// own span. That made it a canary for prototypes being given a zero-width
// span: the span contained no position at all, including the name's own
// first column, so the scope-chain walk had nothing to fall back on
// (KindFunction is not globally referenceable by bare name) and both hover
// and goto-definition returned nothing at all.
func TestHoverAndDefinitionOnFileScopeDPIImport(t *testing.T) {
	s := newTestServer()
	const uri = "file:///dpi.sv"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: uri, LanguageID: "systemverilog", Version: 1,
			Text: "import \"DPI-C\" function void c_foo(input int x);\nmodule top;\nendmodule\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	// "c_foo" starts at column 30 of line 0.
	pos := protocol.Position{Line: 0, Character: 32}

	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     pos,
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	if hover == nil {
		t.Fatalf("expected a hover result for a file-scope DPI import")
	}
	content := hover.Contents.(protocol.MarkupContent)
	if !strings.Contains(content.Value, "c_foo") {
		t.Errorf("hover text %q does not mention c_foo", content.Value)
	}

	def, err := s.TextDocumentDefinition(nil, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     pos,
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentDefinition: %v", err)
	}
	locs, ok := def.([]protocol.Location)
	if !ok || len(locs) == 0 {
		t.Fatalf("expected a definition for a file-scope DPI import, got %#v", def)
	}
	if locs[0].Range.Start.Line != 0 {
		t.Errorf("definition points at line %d, want 0", locs[0].Range.Start.Line)
	}
}

// LSP requires a documentSymbol's selectionRange to be contained in its
// range. A prototype whose span collapsed to zero width violated that for
// every extern/pure-virtual/DPI declaration.
func TestDocumentSymbolPrototypeSelectionRangeInsideRange(t *testing.T) {
	s := newTestServer()
	const uri = "file:///proto.sv"
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: uri, LanguageID: "systemverilog", Version: 1,
			Text: "class c;\n  extern function void bar();\nendclass\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	result, err := s.TextDocumentDocumentSymbol(nil, &protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
	if err != nil {
		t.Fatalf("TextDocumentDocumentSymbol: %v", err)
	}
	syms, ok := result.([]protocol.DocumentSymbol)
	if !ok || len(syms) == 0 {
		t.Fatalf("expected document symbols, got %#v", result)
	}
	assertSelectionRangeContained(t, syms)
}

func assertSelectionRangeContained(t *testing.T, syms []protocol.DocumentSymbol) {
	t.Helper()
	for _, sym := range syms {
		sel, rng := sym.SelectionRange, sym.Range
		beforeStart := sel.Start.Line < rng.Start.Line ||
			(sel.Start.Line == rng.Start.Line && sel.Start.Character < rng.Start.Character)
		afterEnd := sel.End.Line > rng.End.Line ||
			(sel.End.Line == rng.End.Line && sel.End.Character > rng.End.Character)
		if beforeStart || afterEnd {
			t.Errorf("symbol %q: selectionRange %+v is not contained in range %+v", sym.Name, sel, rng)
		}
		assertSelectionRangeContained(t, sym.Children)
	}
}

// Occurrences deliberately record keyword tokens, so occByName["begin"]
// holds every "begin" in the workspace. A keyword never resolves, so the
// query fell into the unscoped fallback and materialized that entire list
// on every cursor move -- then threw away everything outside this file.
func TestDocumentHighlightOnAKeywordReturnsNothing(t *testing.T) {
	s := newTestServer()
	openDoc(t, s, "file:///top.sv", "module top;\n  initial begin\n    x = 1;\n  end\nendmodule\n")

	got, err := s.TextDocumentDocumentHighlight(nil, &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///top.sv"},
			Position:     protocol.Position{Line: 1, Character: 11}, // "begin"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("expected no highlights for a keyword, got %+v", got)
	}
}

// The restriction moved into the index, so confirm ordinary highlighting
// still behaves: every occurrence in this file, nothing from another.
func TestDocumentHighlightStillCoversTheWholeFile(t *testing.T) {
	s := newTestServer()
	openDoc(t, s, "file:///top.sv", "module top;\n  logic sig;\n  assign sig = 1;\n  assign x = sig;\nendmodule\n")
	openDoc(t, s, "file:///other.sv", "module other;\n  logic sig;\nendmodule\n")

	got, err := s.TextDocumentDocumentHighlight(nil, &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: "file:///top.sv"},
			Position:     protocol.Position{Line: 1, Character: 8},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("expected the declaration and both uses, got %+v", got)
	}
}

// declarationPart is the index's rendering of the declaration, the part of a
// hover before the semantic section that follows a "---" rule.
func declarationPart(value string) string {
	decl, _, _ := strings.Cut(value, "\n\n---\n\n")
	return decl
}

func hoverAt(t *testing.T, s *Server, uri string, line, character int) *protocol.Hover {
	t.Helper()
	hover, err := s.TextDocumentHover(nil, &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     protocol.Position{Line: protocol.UInteger(line), Character: protocol.UInteger(character)},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentHover: %v", err)
	}
	return hover
}

func openText(t *testing.T, s *Server, uri, text string) {
	t.Helper()
	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: "systemverilog", Version: 1, Text: text},
	}); err != nil {
		t.Fatal(err)
	}
}

// Hovering a use of a signal shows both what it was declared as (from the
// index) and what the expression around it means (from the semantic model).
func TestHoverShowsDeclarationAndSemanticMeaning(t *testing.T) {
	s := newTestServer()
	openText(t, s, "file:///h.sv", "module m #(parameter W = 4);\n  logic [W-1:0] a, b;\n  logic [W:0] sum;\n  assign sum = a + b;\nendmodule\n")
	hover := hoverAt(t, s, "file:///h.sv", 3, 15)
	if hover == nil {
		t.Fatal("expected a hover")
	}
	value := hover.Contents.(protocol.MarkupContent).Value
	decl, sem, found := strings.Cut(value, "\n\n---\n\n")
	if !found {
		t.Fatalf("expected a declaration and a semantic section, got %q", value)
	}
	if decl != "```systemverilog\nlogic [W - 1:0] a\n```" {
		t.Errorf("declaration part: %q", decl)
	}
	for _, want := range []string{"`a` : `logic [3:0]` (4 bits)", "in `a + b` : `logic [3:0]` (4 bits, 5 in this assignment)"} {
		if !strings.Contains(sem, want) {
			t.Errorf("semantic part missing %q: %q", want, sem)
		}
	}
}

// A literal has no declaration, but its type and value are still worth
// showing.
func TestHoverOnLiteralShowsOnlySemanticMeaning(t *testing.T) {
	s := newTestServer()
	openText(t, s, "file:///l.sv", "module m;\n  logic [7:0] x;\n  assign x = 8'hF0 + 1;\nendmodule\n")
	hover := hoverAt(t, s, "file:///l.sv", 2, 15)
	if hover == nil {
		t.Fatal("expected a hover on the literal")
	}
	value := hover.Contents.(protocol.MarkupContent).Value
	if strings.Contains(value, "systemverilog") || !strings.Contains(value, "= `240`") {
		t.Fatalf("got %q", value)
	}
}

// Hover on a modport written after an element of an interface array shows
// the modport, as it does after a plain instance.
func TestHoverOnModportOfInterfaceArrayElement(t *testing.T) {
	s := newTestServer()
	src := "interface bus_if;\n  logic v;\n  modport mi (input v);\nendinterface\n" +
		"module leaf (bus_if.mi b);\nendmodule\n" +
		"module top;\n  bus_if bus [3:0] ();\n  leaf u1 (.b(bus[2].mi));\nendmodule\n"
	openDoc(t, s, "file:///top.sv", src)
	line := "  leaf u1 (.b(bus[2].mi));"
	h := hoverAt(t, s, "file:///top.sv", 8, strings.LastIndex(line, "mi"))
	if h == nil {
		t.Fatal("no hover")
	}
	content, ok := h.Contents.(protocol.MarkupContent)
	if !ok || content.Value != "```systemverilog\nmodport mi (input v)\n```" {
		t.Fatalf("hover = %+v", h.Contents)
	}
}

// A later typedef must not capture a use of an outer type, including
// the type on the right of "typedef t t" (LRM 6.18).
func TestLexicalTypeDeclarationOrder(t *testing.T) {
	const uri = "file:///order.sv"
	for _, tt := range []struct {
		name, src       string
		line, col, want int
		decl            string
	}{
		{"outer", "typedef int t;\nmodule m;\n  t x;\n  typedef byte t;\nendmodule", 2, 2, 0, "typedef int t"},
		{"dimension", "typedef int t;\nmodule m;\n  typedef byte t [$bits(t)];\nendmodule", 2, 24, 0, "typedef int t"},
		{"aggregate member", "typedef int t;\nmodule m;\n  typedef struct { t f; } t;\nendmodule", 2, 19, 2, "typedef struct"},
		{"same line", "typedef int t;\nclass C;\n  typedef t t;\nendclass", 2, 10, 0, "typedef int t"},
		{"inner", "typedef int t;\nmodule m;\n  typedef byte t;\n  t x;\nendmodule", 3, 2, 2, "typedef byte t"},
		{"import", "package p; typedef int t; endpackage\nimport p::*;\nmodule m;\n  t x;\n  typedef byte t;\nendmodule", 3, 2, 0, "typedef int t"},
		{"nearer import", "typedef int t;\npackage p; typedef byte t; endpackage\nmodule m; import p::t;\nclass c;\n  t x;\n  typedef string t;\nendclass endmodule", 4, 2, 1, "typedef byte t"},
		{"nearer of two imports", "package q; typedef int t; endpackage\npackage p; typedef byte t; endpackage\nimport q::*; module m; import p::t;\nclass c;\n  t x;\n  typedef string t;\nendclass endmodule", 4, 2, 1, "typedef byte t"},
		{"later import", "package p; typedef int t; endpackage\npackage q; typedef byte t; endpackage\nimport p::*;\nmodule m;\n  t x;\n  import q::*;\nendmodule", 4, 2, 0, "typedef int t"},
		{"class", "typedef int t;\nmodule m;\n  t x;\n  class t; endclass\nendmodule", 2, 2, 0, "typedef int t"},
		{"type parameter", "typedef int t;\nmodule m;\n  t x;\n  localparam type t = byte;\nendmodule", 2, 2, 0, "typedef int t"},
		{"fallback", "module m;\n  t x;\n  typedef byte t;\nendmodule", 1, 2, 2, "typedef byte t"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer()
			openText(t, s, uri, tt.src)
			got := definitionAt(t, s, uri, tt.line, tt.col)
			if len(got) != 1 || int(got[0].Range.Start.Line) != tt.want {
				t.Errorf("definition %v, want line %d", got, tt.want)
			}
			h := hoverAt(t, s, uri, tt.line, tt.col)
			if h == nil || !strings.Contains(h.Contents.(protocol.MarkupContent).Value, tt.decl) {
				t.Errorf("hover %v, want %q", h, tt.decl)
			}
		})
	}
}

// Equally close wildcard imports remain ambiguous even when an outer
// scope also supplies a type of that name.
func TestLexicalTypeImportsAtSameDepth(t *testing.T) {
	const uri = "file:///order.sv"
	s := newTestServer()
	openText(t, s, uri, "typedef int t;\npackage p; typedef byte t; endpackage\npackage q; typedef bit t; endpackage\nmodule m; import p::*; import q::*;\n  t x;\nendmodule")
	got := definitionAt(t, s, uri, 4, 2)
	if len(got) != 2 || got[0].Range.Start.Line != 1 || got[1].Range.Start.Line != 2 {
		t.Errorf("definition %v, want both imported types", got)
	}
}

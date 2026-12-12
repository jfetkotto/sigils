package sv

import (
	"math/rand/v2"
	"strings"
	"testing"

	svtoken "github.com/jfetkotto/svparse/v2/token"
)

func TestInstantiationContextAtInsideEmptyParens(t *testing.T) {
	text := "module top;\n  leaf u_leaf (\n  );\nendmodule\n"
	// Cursor on the blank line inside the parens.
	name, connected, ok := InstantiationContextAt(text, 2, 2)
	if !ok {
		t.Fatalf("expected ok")
	}
	if name != "leaf" {
		t.Fatalf("moduleName = %q, want \"leaf\"", name)
	}
	if len(connected) != 0 {
		t.Fatalf("expected no connected ports, got %v", connected)
	}
}

func TestInstantiationContextAtSameLine(t *testing.T) {
	text := "module top;\n  leaf u_leaf ()\nendmodule\n"
	// Cursor between the parens on the same line.
	name, _, ok := InstantiationContextAt(text, 1, 15)
	if !ok || name != "leaf" {
		t.Fatalf("InstantiationContextAt = %q, %v", name, ok)
	}
}

func TestInstantiationContextAtExcludesConnectedPorts(t *testing.T) {
	text := "module top;\n  leaf u_leaf (\n    .clk(sys_clk),\n    .\n  );\nendmodule\n"
	// Cursor right after the "." on the last (incomplete) line.
	name, connected, ok := InstantiationContextAt(text, 3, 5)
	if !ok || name != "leaf" {
		t.Fatalf("InstantiationContextAt = %q, %v", name, ok)
	}
	if !connected["clk"] {
		t.Fatalf("expected \"clk\" to be recorded as already connected, got %v", connected)
	}
}

func TestInstantiationContextAtNotInsideAnyParens(t *testing.T) {
	text := "module top;\n  leaf u_leaf ();\nendmodule\n"
	if _, _, ok := InstantiationContextAt(text, 2, 0); ok {
		t.Fatalf("expected no instantiation context outside any parens")
	}
}

func TestInstantiationContextAtNestedFunctionCallDoesNotConfuseDepth(t *testing.T) {
	text := "module top;\n  leaf u_leaf (\n    .data(clog2(WIDTH)),\n    .\n  );\nendmodule\n"
	name, connected, ok := InstantiationContextAt(text, 3, 5)
	if !ok || name != "leaf" {
		t.Fatalf("InstantiationContextAt = %q, %v", name, ok)
	}
	if !connected["data"] {
		t.Fatalf("expected \"data\" to be recorded as connected despite its nested clog2(...) call, got %v", connected)
	}
	if len(connected) != 1 {
		t.Fatalf("expected exactly one connected port, got %v", connected)
	}
}

func TestInstantiationContextAtRequiresTwoIdentifiersBeforeParen(t *testing.T) {
	// A bare function call, not an instantiation -- only one identifier
	// (not two) directly precedes the "(".
	text := "module top;\n  foo(\n  );\nendmodule\n"
	if _, _, ok := InstantiationContextAt(text, 2, 2); ok {
		t.Fatalf("expected no instantiation context for a plain call with only one preceding identifier")
	}
}

func TestInstantiationContextAtParameterOverrides(t *testing.T) {
	// "my_mod #(.W(4)) u0 (" -- the dominant shape in real RTL. The closing
	// ')' of the override list sits where a naive scan expects the
	// module-type identifier, which must not make this return ok=false.
	text := "module top;\n  my_mod #(.W(4)) u0 (\n  );\nendmodule\n"
	name, connected, ok := InstantiationContextAt(text, 2, 2)
	if !ok || name != "my_mod" {
		t.Fatalf("InstantiationContextAt = %q, %v", name, ok)
	}
	if len(connected) != 0 {
		t.Fatalf("expected no connected ports, got %v", connected)
	}
}

func TestInstantiationContextAtParameterOverridesWithConnection(t *testing.T) {
	text := "module top;\n  my_mod #(.W(4)) u0 (\n    .clk(clk),\n    .\n  );\nendmodule\n"
	name, connected, ok := InstantiationContextAt(text, 3, 5)
	if !ok || name != "my_mod" {
		t.Fatalf("InstantiationContextAt = %q, %v", name, ok)
	}
	if !connected["clk"] {
		t.Fatalf("expected \"clk\" to be recorded as already connected, got %v", connected)
	}
}

func TestInstantiationContextAtParameterOverridesWithNestedCall(t *testing.T) {
	// A nested function call inside the override list's own parens
	// ("#(.W($clog2(4)))") must not desync the balanced-paren walk back
	// to the module type.
	text := "module top;\n  my_mod #(.W($clog2(4))) u0 (\n  );\nendmodule\n"
	name, _, ok := InstantiationContextAt(text, 2, 2)
	if !ok || name != "my_mod" {
		t.Fatalf("InstantiationContextAt = %q, %v", name, ok)
	}
}

func TestInstantiationContextAtInstanceArray(t *testing.T) {
	// "leaf u_leaf[3] (" -- an instance array; the ']' must not be
	// mistaken for the instance name itself.
	text := "module top;\n  leaf u_leaf[3] (\n  );\nendmodule\n"
	name, _, ok := InstantiationContextAt(text, 2, 2)
	if !ok || name != "leaf" {
		t.Fatalf("InstantiationContextAt = %q, %v", name, ok)
	}
}

func TestInstantiationContextAtParameterOverridesAndInstanceArray(t *testing.T) {
	text := "module top;\n  my_mod #(.W(4)) u_leaf[3] (\n  );\nendmodule\n"
	name, _, ok := InstantiationContextAt(text, 2, 2)
	if !ok || name != "my_mod" {
		t.Fatalf("InstantiationContextAt = %q, %v", name, ok)
	}
}

func TestInstantiationPortNameAtMatchesConnectedPort(t *testing.T) {
	text := "module top;\n  leaf u_leaf (\n    .clk(sig)\n  );\nendmodule\n"
	line := "    .clk(sig)"
	word, start, ok := WordAt(text, 2, strings.Index(line, "clk"))
	if !ok || word != "clk" {
		t.Fatalf("WordAt = %q, %v", word, ok)
	}
	moduleName, ok := InstantiationPortNameAt(text, 2, word, start)
	if !ok || moduleName != "leaf" {
		t.Fatalf("InstantiationPortNameAt = %q, %v, want (\"leaf\", true)", moduleName, ok)
	}
}

func TestInstantiationPortNameAtRejectsConnectionValue(t *testing.T) {
	text := "module top;\n  leaf u_leaf (\n    .clk(sig)\n  );\nendmodule\n"
	line := "    .clk(sig)"
	word, start, ok := WordAt(text, 2, strings.Index(line, "sig"))
	if !ok || word != "sig" {
		t.Fatalf("WordAt = %q, %v", word, ok)
	}
	if _, ok := InstantiationPortNameAt(text, 2, word, start); ok {
		t.Fatalf("expected sig (a connection value, not a port name) not to match")
	}
}

func TestInstantiationPortNameAtRejectsOutsideInstantiation(t *testing.T) {
	text := "module top;\n  logic clk;\nendmodule\n"
	line := "  logic clk;"
	word, start, ok := WordAt(text, 1, strings.Index(line, "clk"))
	if !ok || word != "clk" {
		t.Fatalf("WordAt = %q, %v", word, ok)
	}
	if _, ok := InstantiationPortNameAt(text, 1, word, start); ok {
		t.Fatalf("expected no match outside any instantiation")
	}
}

func TestInstantiationParamContextAtInsideHashParens(t *testing.T) {
	text := "module top;\n  my_mod #(\n    .WIDTH(8),\n    .\n  ) u0 (\n  );\nendmodule\n"
	// Cursor right after the "." on the incomplete line.
	name, connected, ok := InstantiationParamContextAt(text, 3, 5)
	if !ok || name != "my_mod" {
		t.Fatalf("InstantiationParamContextAt = %q, %v", name, ok)
	}
	if !connected["WIDTH"] {
		t.Fatalf("expected \"WIDTH\" to be recorded as already connected, got %v", connected)
	}
}

func TestInstantiationParamNameAtMatchesConnectedParam(t *testing.T) {
	text := "module top;\n  my_mod #(.WIDTH(8)) u0 (\n  );\nendmodule\n"
	line := "  my_mod #(.WIDTH(8)) u0 ("
	word, start, ok := WordAt(text, 1, strings.Index(line, "WIDTH"))
	if !ok || word != "WIDTH" {
		t.Fatalf("WordAt = %q, %v", word, ok)
	}
	moduleName, ok := InstantiationParamNameAt(text, 1, word, start)
	if !ok || moduleName != "my_mod" {
		t.Fatalf("InstantiationParamNameAt = %q, %v, want (\"my_mod\", true)", moduleName, ok)
	}
}

func TestInstantiationParamNameAtDoesNotMatchPortConnection(t *testing.T) {
	text := "module top;\n  leaf u_leaf (.clk(sig));\nendmodule\n"
	line := "  leaf u_leaf (.clk(sig));"
	word, start, ok := WordAt(text, 1, strings.Index(line, "clk"))
	if !ok || word != "clk" {
		t.Fatalf("WordAt = %q, %v", word, ok)
	}
	if _, ok := InstantiationParamNameAt(text, 1, word, start); ok {
		t.Fatalf("expected a port connection's name not to be mistaken for a parameter override")
	}
}

func TestIncludePathInFindsThePathUnderTheCursor(t *testing.T) {
	src := "`include \"defs.svh\"\n"
	toks := Lex(src)
	// "`include \"defs.svh\"" -- columns: 0 '`', 1-7 "include", 9 '"', 10 'd'.
	for name, character := range map[string]int{
		"on the directive": 3,
		"on the basename":  11,
		"on the extension": 16,
		"on the quote":     9,
	} {
		t.Run(name, func(t *testing.T) {
			path, inDirective, ok := IncludePathIn(toks, 0, character)
			if !inDirective || !ok {
				t.Fatalf("IncludePathIn(0, %d) = %q, %v, %v", character, path, inDirective, ok)
			}
			if path != "defs.svh" {
				t.Fatalf("path = %q, want \"defs.svh\"", path)
			}
		})
	}
}

func TestIncludePathInIgnoresACursorElsewhere(t *testing.T) {
	toks := Lex("module top;\n  bus_t data;\nendmodule\n")
	if _, inDirective, _ := IncludePathIn(toks, 1, 4); inDirective {
		t.Fatalf("expected no directive at an ordinary identifier")
	}
}

func TestIncludePathInReportsAMacroArgumentAsUnanswerable(t *testing.T) {
	// "`include `PATH_MACRO" -- the path is only known after preprocessing and
	// this lookup only lexes, so there is none to hand back, but the cursor IS
	// on a directive and must not fall through to resolving "PATH_MACRO" as an
	// identifier.
	toks := Lex("`include `PATH_MACRO\n")
	path, inDirective, ok := IncludePathIn(toks, 0, 3)
	if !inDirective || ok || path != "" {
		t.Fatalf("IncludePathIn = %q, %v, %v; want \"\", true, false", path, inDirective, ok)
	}
}

func TestIncludePathInDistinguishesTwoDirectivesOnOneLine(t *testing.T) {
	src := "`include \"a.svh\" `include \"b.svh\"\n"
	toks := Lex(src)
	if path, _, ok := IncludePathIn(toks, 0, 11); !ok || path != "a.svh" {
		t.Fatalf("first directive: path = %q, ok = %v", path, ok)
	}
	if path, _, ok := IncludePathIn(toks, 0, 28); !ok || path != "b.svh" {
		t.Fatalf("second directive: path = %q, ok = %v", path, ok)
	}
}

// innermostOpenParen walks backward from the cursor; it must agree with
// the forward stack scan it replaced, which ignores a ")" with nothing
// open, on any mix of parens.
func TestInnermostOpenParenMatchesAForwardStackScan(t *testing.T) {
	forward := func(toks []svtoken.Token) (int, bool) {
		var open []int
		for i, tok := range toks {
			switch tok.Kind {
			case svtoken.KindLParen:
				open = append(open, i)
			case svtoken.KindRParen:
				if len(open) > 0 {
					open = open[:len(open)-1]
				}
			}
		}
		if len(open) == 0 {
			return 0, false
		}
		return open[len(open)-1], true
	}
	kinds := []svtoken.Kind{svtoken.KindLParen, svtoken.KindRParen, svtoken.KindIdent}
	rng := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		toks := make([]svtoken.Token, rng.IntN(12))
		for i := range toks {
			toks[i].Kind = kinds[rng.IntN(len(kinds))]
		}
		wantIdx, wantOK := forward(toks)
		if gotIdx, gotOK := innermostOpenParen(toks); gotIdx != wantIdx || gotOK != wantOK {
			t.Fatalf("innermostOpenParen(%v) = (%d, %v), want (%d, %v)", toks, gotIdx, gotOK, wantIdx, wantOK)
		}
	}
}

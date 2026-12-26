package sv

import (
	"strings"
	"testing"
)

// pastedAt asks MacroPastingWord about the word marked with "^" before it.
func pastedAt(t *testing.T, ix *Index, uri, marked string) string {
	t.Helper()
	before, after, ok := strings.Cut(marked, "^")
	if !ok {
		t.Fatal("no ^ in the text")
	}
	text := before + after
	line := strings.Count(before, "\n")
	char := UTF16Len(before[strings.LastIndexByte(before, '\n')+1:])
	word, start, ok := WordAt(text, line, char)
	if !ok || start != char {
		t.Fatalf("no word at the mark in %q", marked)
	}
	ix.SetFile(uri, text)
	macro, pasted := ix.MacroPastingWord(uri, text, Lex(text), line, start, word)
	if pasted != (macro != "") {
		t.Errorf("got macro %q with ok %v", macro, pasted)
	}
	return macro
}

func TestMacroPastingWord(t *testing.T) {
	const m = "module m;\n"
	tests := []struct{ name, text, want string }{
		{"suffix", "`define R(n) logic n``_q;\n" + m + "`R(^foo)\nendmodule", "R"},
		{"prefix", "`define R(n) logic r_``n;\n" + m + "`R(^foo)\nendmodule", "R"},
		{"passed through", "`define R(n) logic n;\n" + m + "`R(^foo)\nendmodule", ""},
		{"system name", "`define R(n) initial $``n;\n" + m + "`R(^foo)\nendmodule", "R"},

		// Which argument.
		{"other argument", "`define R(a, n) logic n``_q = a;\n" + m + "`R(^foo, bar)\nendmodule", ""},
		{"after nested brackets", "`define R(a, n) logic n``_q = a;\n" + m + "`R({f(1, 2), x[3], '{4, 5}}, ^foo)\nendmodule", "R"},
		{"inside nested brackets", "`define R(a, n) logic n``_q = a;\n" + m + "`R({f(1, ^foo), 2}, bar)\nendmodule", ""},
		{"after a comma in a string", "`define R(a, n) string n``_q = a;\n" + m + "`R(\"x, y)\", ^foo)\nendmodule", "R"},
		{"after an attribute", "`define R(a, n) logic n``_q;\n" + m + "`R(@(*), ^foo)\nendmodule", "R"},
		{"same word in both, at the plain one", "`define R(a, n) logic n``_q = a;\n" + m + "`R(^foo, foo)\nendmodule", ""},
		{"not the end that is joined", "`define R(n) assign x = n``_q;\n" + m + "`R(^foo + bar)\nendmodule", ""},
		{"the end that is joined", "`define R(n) assign x = n``_q;\n" + m + "`R(foo + ^bar)\nendmodule", "R"},
		{"nested call that pastes", "`define ID(n) n\n`define R(n) n``_q\n" + m + "assign x = `ID(`R(^foo));\nendmodule", "R"},
		{"nested call that does not", "`define ID(n) n\n`define R(n) logic r = n;\n" + m + "`R(`ID(^foo))\nendmodule", ""},
		{"several lines", "`define R(a, n) \\\n  logic \\\n  n``_q;\n" + m + "`R(\n  1, // foo, (\n  ^foo\n)\nendmodule", "R"},
		{"empty argument before", "`define R(a, n) logic n``_q;\n" + m + "`R(, ^foo)\nendmodule", "R"},
		{"joined to an empty argument", "`define R(n, s) logic n``s;\n" + m + "`R(^foo, )\nendmodule", ""},
		{"joined to a default", "`define R(n, s=_q) logic n``s;\n" + m + "`R(^foo)\nendmodule", "R"},

		// What counts as a paste.
		{"spaces around the paste", "`define R(n) logic n `` _q;\n" + m + "`R(^foo)\nendmodule", ""},
		{"formal is part of a word", "`define R(n) logic nn``_q; logic n;\n" + m + "`R(^foo)\nendmodule", ""},
		{"in a string", "`define R(n) string s = \"n``_q\"; logic n;\n" + m + "`R(^foo)\nendmodule", ""},
		{"in a comment", "`define R(n) logic n; // n``_q\n" + m + "`R(^foo)\nendmodule", ""},
		{"in a macro string", "`define R(n) string s = `\"n``_q`\"; logic n;\n" + m + "`R(^foo)\nendmodule", ""},
		{"beside a dot", "`define R(n) assign x = n``.y;\n" + m + "`R(^foo)\nendmodule", ""},

		// Which macro.
		{"object-like", "`define R leaf_``x u\n" + m + "`R (^foo);\nendmodule", ""},
		{"unknown", m + "`R(^foo)\nendmodule", ""},
		{"later definition pastes", "`define R(n) logic n;\n" + m + "`R(^foo)\nendmodule\n`define R(n) logic n``_q;\n", ""},
		{"earlier definition pasted", "`define R(n) logic n``_q;\n`define R(n) logic n;\n" + m + "`R(^foo)\nendmodule", ""},
		{"undefined again", "`define R(n) logic n``_q;\n`undef R\n" + m + "`R(^foo)\nendmodule", ""},
		{"inactive branch", "`define R(n) logic n``_q;\n" + m + "`ifdef NO\n`R(^foo)\n`endif\nendmodule", ""},
		{"forwarded", "`define P(n) n``_q\n`define R(n) logic `P(n);\n" + m + "`R(^foo)\nendmodule", "R"},
		{"forwarded in a circle", "`define P(n) `R(n)\n`define R(n) `P(n)\n" + m + "`R(^foo)\nendmodule", ""},
		{"names a macro", "`define m_foo logic x;\n`define R(n) `m_``n\n" + m + "`R(^foo)\nendmodule", "R"},

		// Not an argument.
		{"outside a call", "`define R(n) logic n``_q;\n" + m + "logic ^foo; `R(foo)\nendmodule", ""},
		{"in a function call", m + "initial f(^foo);\nendmodule", ""},
		{"formal in the definition", "`define R(^n) logic n``_q;\n" + m + "`R(foo)\nendmodule", ""},
		{"in the body", "`define R(n) logic ^n``_q;\n" + m + "`R(foo)\nendmodule", ""},
		{"unclosed call", "`define R(n) logic n``_q;\n" + m + "`R(^foo\nendmodule", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pastedAt(t, NewIndex(), "file:///a.sv", tt.text); got != tt.want {
				t.Errorf("got macro %q, want %q", got, tt.want)
			}
		})
	}
}

// The cursor on the macro's own name is on no argument.
func TestMacroPastingWordOnTheMacroName(t *testing.T) {
	const text = "`define R(n) logic n``_q;\nmodule m; `R(foo) endmodule\n"
	if macro, ok := NewIndex().MacroPastingWord("file:///a.sv", text, Lex(text), 1, 11, "R"); ok {
		t.Errorf("got %q", macro)
	}
}

// The definitions are those the file's scan starts from: a macro of an earlier
// file of the unit (LRM 3.12.1) counts, one of a later file does not.
func TestMacroPastingWordInAUnit(t *testing.T) {
	files := map[string]string{
		"file:///defs.sv": "`define R(n) logic n``_q;\n",
		"file:///use.sv":  "module m;\n`R(foo)\n`L(foo)\nendmodule\n",
		"file:///last.sv": "`define L(n) logic n``_q;\n",
	}
	ix := NewIndex()
	ix.SetUnit([]string{"file:///defs.sv", "file:///use.sv", "file:///last.sv"}, func(uri string) (string, bool) {
		text, ok := files[uri]
		return text, ok
	})
	if got := pastedAt(t, ix, "file:///use.sv", "module m;\n`R(^foo)\n`L(foo)\nendmodule\n"); got != "R" {
		t.Errorf("macro of an earlier file: got %q, want R", got)
	}
	if got := pastedAt(t, ix, "file:///use.sv", "module m;\n`R(foo)\n`L(^foo)\nendmodule\n"); got != "" {
		t.Errorf("macro of a later file: got %q, want none", got)
	}
}

// Positions and text that do not agree, as after a stale request, are no paste.
func TestMacroPastingWordOffTheText(t *testing.T) {
	const text = "`define R(n) n``_q\n`R(foo)\n"
	toks := Lex(text)
	for _, short := range []string{"", "`R", "`define R(n) n``_q\n`R("} {
		if macro, ok := NewIndex().MacroPastingWord("file:///a.sv", short, toks, 1, 3, "foo"); ok {
			t.Errorf("%q: got %q", short, macro)
		}
	}
	for _, at := range [][2]int{{-1, 0}, {0, -1}, {1, 99}, {99, 0}} {
		if macro, ok := NewIndex().MacroPastingWord("file:///a.sv", text, toks, at[0], at[1], "foo"); ok {
			t.Errorf("%v: got %q", at, macro)
		}
	}
}

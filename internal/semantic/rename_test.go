package semantic

import (
	"fmt"
	"testing"
)

// renameFor returns "line" of every location RenameLocations gives for the name
// at (line, char) of a single-file workspace.
func renameFor(t *testing.T, text string, line, char int, name string) []string {
	t.Helper()
	s := serviceFor(t, "file:///r.sv", text)
	locs, ok := s.RenameLocations("file:///r.sv", line, char, name)
	if !ok {
		t.Fatalf("no answer for %s at %d:%d", name, line, char)
	}
	var out []string
	for _, l := range locs {
		out = append(out, fmt.Sprintf("%d", l.Line))
	}
	return out
}

// Two classes share a member name. A member selected through a handle is
// attributed to the handle's class (LRM 8.5), a struct field to neither.
func TestRenameLocationsOfClassMember(t *testing.T) {
	text := "class a;\n  int x;\nendclass\nclass b;\n  int x;\nendclass\n" +
		"module m;\n  typedef struct { int x; } s_t;\n  a ha = new;\n  b hb = new;\n  s_t st;\n" +
		"  initial begin\n    ha.x = 1;\n    hb.x = 2;\n    st.x = 3;\n  end\nendmodule\n"
	got := renameFor(t, text, 1, 6, "x")
	if fmt.Sprint(got) != "[1 12]" {
		t.Errorf("got %v, want the declaration and ha.x (lines 1, 12)", got)
	}
}

// A member select on a type the model does not know may be the member, so it
// is kept; one on a known other class is not.
func TestRenameLocationsKeepsUnknownMemberSelects(t *testing.T) {
	text := "class a;\n  int x;\nendclass\nmodule m;\n  a ha = new;\n  nosuch_t hu;\n  initial begin\n    ha.x = 1;\n    hu.x = 2;\n  end\nendmodule\n"
	got := renameFor(t, text, 1, 6, "x")
	if fmt.Sprint(got) != "[1 7 8]" {
		t.Errorf("got %v, want lines 1, 7 and 8", got)
	}
}

// A hierarchical name through an instance is the signal it names (LRM 23.6).
func TestRenameLocationsOfHierarchicalName(t *testing.T) {
	text := "module leaf;\n  logic sig;\nendmodule\nmodule top;\n  leaf u();\n  initial u.sig = 1;\nendmodule\n"
	got := renameFor(t, text, 1, 8, "sig")
	if fmt.Sprint(got) != "[1 5]" {
		t.Errorf("got %v, want lines 1 and 5", got)
	}
}

func TestSymbolKindAt(t *testing.T) {
	s := serviceFor(t, "file:///r.sv", "module m;\n  function int f(int a);\n    return a;\n  endfunction\nendmodule\n")
	if got := s.SymbolKindAt("file:///r.sv", 2, 11); got != "argument" {
		t.Errorf("got %q, want argument", got)
	}
}

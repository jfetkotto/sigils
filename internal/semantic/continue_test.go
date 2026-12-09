package semantic

import (
	"testing"

	"github.com/jfetkotto/svparse/v2/ast"
	"github.com/jfetkotto/svparse/v2/parser"
	"github.com/jfetkotto/svparse/v2/preprocessor"
)

func parsed(path, text string) *ast.File {
	toks, _ := preprocessor.Preprocess(path, text, nil)
	f, _ := parser.Parse(path, toks)
	return f
}

// After an edit to one module, the next model keeps the scopes of the files
// that did not change, which is what lets what was built from them be kept.
func TestEditKeepsTheScopesOfUntouchedFiles(t *testing.T) {
	leaf := parsed("file:///leaf.sv", "module leaf; endmodule\n")
	top := parsed("file:///top.sv", "module top; leaf u(); endmodule\n")
	files := []*ast.File{leaf, top}
	gen := uint64(1)
	s := New(func() Snapshot { return Snapshot{Files: files, Generation: gen} })
	s.Diagnostics()
	if n := s.checker.model.ReusedFiles(); n != 0 {
		t.Fatalf("the first model reused %d files", n)
	}
	files = []*ast.File{leaf, parsed("file:///top.sv", "module top; leaf u(); logic x; endmodule\n")}
	gen++
	s.Diagnostics()
	if n := s.checker.model.ReusedFiles(); n != 1 {
		t.Errorf("the model after an edit kept the scopes of %d files, want 1", n)
	}
}

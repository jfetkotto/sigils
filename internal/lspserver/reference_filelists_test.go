package lspserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/semantic"
	"github.com/jfetkotto/sigils/internal/sv"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// referenceWorkspace is the shape of a dual-flow design: the ASIC build's top
// has a port that only exists under PROTOTYPE, and the interface it uses is
// declared only in the FPGA build's files.
func referenceWorkspace(t *testing.T) (s *Server, topPath, ifPath string) {
	t.Helper()
	dir := t.TempDir()
	topPath = filepath.Join(dir, "asic", "top.sv")
	ifPath = filepath.Join(dir, "fpga", "in_Fpga.sv")
	for _, d := range []string{"asic", "fpga"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFileT(t, topPath, "module top(\n`ifdef PROTOTYPE\n  in_Fpga uin_Fpga,\n`endif\n  input logic a);\nendmodule\n")
	writeFileT(t, ifPath, "`ifdef PROTOTYPE\ninterface in_Fpga;\nendinterface\n`endif\n")

	s = newTestServer()
	d := &fakeDiscoverer{files: []workspace.SourceFile{
		{LogicalPath: topPath, ResolvedPath: evalSymT(t, topPath)},
		{LogicalPath: ifPath, ResolvedPath: evalSymT(t, ifPath), Reference: true, Defines: map[string]string{"PROTOTYPE": ""}},
	}}
	s.buildIndex(context.Background(), d)
	return s, topPath, ifPath
}

// The interface is declared only in a reference file, scanned under its own
// PROTOTYPE, so goto-definition on it resolves even though the design's own
// view never defines PROTOTYPE.
func TestReferenceFileDeclarationResolves(t *testing.T) {
	s, topPath, ifPath := referenceWorkspace(t)
	uri := pathToURI(topPath)
	openText(t, s, uri, "module top(\n`ifdef PROTOTYPE\n  in_Fpga uin_Fpga,\n`endif\n  input logic a);\nendmodule\n")

	locs, err := s.TextDocumentDefinition(nil, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
			Position:     protocol.Position{Line: 2, Character: 4},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := locs.([]protocol.Location)
	if len(got) != 1 || got[0].URI != pathToURI(ifPath) {
		t.Fatalf("goto-definition on in_Fpga = %+v, want the reference file", locs)
	}
}

// A reference file is not part of the design: the semantic model has none of
// its declarations, and the design's macros do not make PROTOTYPE live.
func TestReferenceFileStaysOutOfTheDesign(t *testing.T) {
	s, topPath, ifPath := referenceWorkspace(t)
	if !s.index.IsReference(pathToURI(ifPath)) || s.index.IsReference(pathToURI(topPath)) {
		t.Fatalf("the FPGA file must be a reference file and the top must not")
	}
	for _, f := range s.index.Snapshot().Files {
		if f.Path == pathToURI(ifPath) {
			t.Errorf("the reference file is in the semantic snapshot")
		}
	}
	for _, d := range s.index.FileDeclarations(pathToURI(topPath)) {
		if d.Name == "uin_Fpga" {
			t.Errorf("PROTOTYPE must stay off in the design's own scan, got %+v", d)
		}
	}
}

// A reference file's syntax errors are shown only while the file is open: it is
// not part of the design the user configured.
func TestReferenceFileDiagnosticsOnlyWhenOpen(t *testing.T) {
	var notified []struct {
		method string
		params any
	}
	s := newTestServer()
	s.setNotify(capturingNotify(&notified))
	s.index.SetFileScope("file:///ref.sv", sv.FileScope{Reference: true})

	s.publishDiagnostics(s.index.SetFile("file:///ref.sv", "42;\nmodule r; endmodule\n"))
	if len(notified) != 0 {
		t.Fatalf("a closed reference file was published: %+v", notified)
	}
	s.publishDiagnostics(s.index.SetFile("file:///design.sv", "42;\nmodule d; endmodule\n"))
	if len(notified) != 1 {
		t.Fatalf("the design file must still be published, got %d", len(notified))
	}
	openText(t, s, "file:///ref.sv", "42;\nmodule r; endmodule\n")
	if len(notified) < 2 {
		t.Fatalf("an open reference file must be published, got %d", len(notified))
	}
}

// A timer can pass the indexing check just before a re-read begins. Take
// its snapshot while the old reference scope is gone but the reference
// file's old tree remains. Both trees then define the same module.
func TestReferenceScopeDuringPass(t *testing.T) {
	for _, kind := range []string{"full", "scoped"} {
		t.Run(kind, func(t *testing.T) {
			const design, ref = "file:///a.sv", "file:///b.sv"
			s := newTestServer()
			scope := sv.FileScope{Reference: true}
			s.index.SetFileScope(ref, scope)
			for _, uri := range []string{design, ref} {
				s.index.SetFile(uri, "module m; endmodule\n")
				s.semDirty[uri] = true
			}
			if kind == "scoped" {
				s.semHaveFull, s.semLastFull = true, s.semScopedAfter+1
			}
			first := true
			s.sem = semantic.New(func() semantic.Snapshot {
				if first {
					first = false
					s.beginIndexing()
					s.index.ClearFileScopes()
				}
				return semantic.Snapshot(s.index.Snapshot())
			})
			s.sem.SetGeneration(s.index.ASTGeneration)
			s.refreshSemantic()
			if first {
				t.Fatal("pass did not take a snapshot")
			}
			if len(s.semDiags) != 0 {
				t.Errorf("committed diagnostics during the re-read: %+v", s.semDiags)
			}
			if kind == "scoped" && (!s.semDirty[design] || !s.semDirty[ref]) {
				t.Error("lost dirty files during indexing")
			}
			s.index.SetFileScope(ref, scope)
			s.endIndexing()
			s.refreshSemantic()
			if len(s.semDiags) != 0 {
				t.Errorf("kept diagnostics of a partial snapshot: %+v", s.semDiags)
			}
			_ = s.Shutdown(nil)
		})
	}
}

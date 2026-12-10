package lspserver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// macroWorkspace indexes a filelist of defs.sv, a library file and pkg.sv.
func macroWorkspace(t *testing.T, cfg workspace.Config) (*Server, func(string) string) {
	t.Helper()
	root := t.TempDir()
	for name, text := range map[string]string{
		"top.f":   "defs.sv\n-v lib.v\npkg.sv\n",
		"defs.sv": "`define DECL localparam int WIDTH = 8;\n",
		"lib.v":   "module lib;\n`ifdef DECL\n  wire leaked;\n`endif\nendmodule\n",
		"pkg.sv":  "package pa;\n  `DECL\nendpackage\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Filelists = []string{"top.f"}
	s := newTestServer()
	s.cfg = cfg
	s.macroDebounce = time.Millisecond
	s.buildIndex(context.Background(), workspace.NewFilelistDiscoverer(workspace.Root{Path: root}, cfg, func(string) {}))
	return s, func(name string) string { return pathToURI(filepath.Join(root, name)) }
}

func declared(s *Server, uri string) []string {
	var out []string
	for _, d := range s.index.FileDeclarations(uri) {
		out = append(out, d.Name)
	}
	slices.Sort(out)
	return out
}

func TestMacrosAreSharedAndFollowEdits(t *testing.T) {
	s, uri := macroWorkspace(t, workspace.Config{})
	if got := declared(s, uri("pkg.sv")); !slices.Equal(got, []string{"WIDTH", "pa"}) {
		t.Errorf("pkg.sv declares %v", got)
	}
	if got := declared(s, uri("lib.v")); !slices.Equal(got, []string{"lib"}) {
		t.Errorf("a library file saw the design's macros: %v", got)
	}
	done := make(chan struct{}, 8)
	s.macroDone = func() { done <- struct{}{} }
	open := &protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI: protocol.DocumentUri(uri("defs.sv")), Version: 1, Text: "`define DECL localparam int DEPTH = 8;\n",
	}}
	if err := s.TextDocumentDidOpen(nil, open); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the later files were not brought up to date")
	}
	if got := declared(s, uri("pkg.sv")); !slices.Equal(got, []string{"DEPTH", "pa"}) {
		t.Errorf("after the edit, pkg.sv declares %v", got)
	}
}

func TestCarryMacrosCanBeTurnedOff(t *testing.T) {
	off := false
	s, uri := macroWorkspace(t, workspace.Config{CarryMacros: &off})
	if got := declared(s, uri("pkg.sv")); !slices.Equal(got, []string{"pa"}) {
		t.Errorf("pkg.sv declares %v", got)
	}
}

// A guarded header listed after its includer keeps its declarations, which
// needs the include resolver and the filelist to name it alike.
func TestGuardedHeaderListedAfterItsIncluder(t *testing.T) {
	root := t.TempDir()
	for name, text := range map[string]string{
		"top.f": "+incdir+.\na.sv\nh.svh\n",
		"a.sv":  "`include \"h.svh\"\nmodule a; endmodule\n",
		"h.svh": "`ifndef H_SVH\n`define H_SVH\npackage pa_h; endpackage\n`endif\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := workspace.Config{Filelists: []string{"top.f"}}
	s := newTestServer()
	s.cfg = cfg
	d := workspace.NewFilelistDiscoverer(workspace.Root{Path: root}, cfg, func(string) {})
	s.buildIndex(context.Background(), d)
	header := pathToURI(filepath.Join(root, "h.svh"))
	if got := declared(s, header); !slices.Equal(got, []string{"pa_h"}) {
		t.Errorf("h.svh declares %v", got)
	}
}

// A header found only through `include, whose text uses macros its includer
// defined first, gets its own scan after the includer's
// (scanIncludeDiscoveredFiles). That scan must start from the includer's
// macros, or it replaces the header's diagnostics with unknown-macro errors.
func TestIncludedHeaderKeepsItsIncludersMacros(t *testing.T) {
	root := t.TempDir()
	for name, text := range map[string]string{
		"top.f":    "+incdir+.\npkg.sv\n",
		"defs.svh": "`define DECL(n) localparam int n = 8;\n",
		"body.svh": "`DECL(WIDTH)\n",
		"pkg.sv":   "`include \"defs.svh\"\npackage pa;\n  `include \"body.svh\"\nendpackage\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := workspace.Config{Filelists: []string{"top.f"}}
	s := newTestServer()
	s.cfg = cfg
	d := workspace.NewFilelistDiscoverer(workspace.Root{Path: root}, cfg, func(string) {})
	s.rebuildIndex(context.Background(), d, nil)
	body := pathToURI(filepath.Join(root, "body.svh"))
	if diags := s.index.Diagnostics(body); len(diags) != 0 {
		t.Errorf("body.svh: %+v", diags)
	}
	if got := declared(s, body); !slices.Equal(got, []string{"WIDTH"}) {
		t.Errorf("body.svh declares %v", got)
	}
}

// A header of case items, which only parses inside its includer, shows no
// errors of its own scan; an edit to its open buffer is checked through its
// includer once the edits pause, a burst of them costing one rescan, and
// closing it goes back to the text on disk at once.
func TestIncludedHeaderEditsAreCheckedInPlace(t *testing.T) {
	root := t.TempDir()
	items := "2'd0: y = 1'b0;\ndefault: y = 1'b1;\n"
	for name, text := range map[string]string{
		"top.f":     "+incdir+.\ntop.sv\n",
		"items.svh": items,
		"top.sv":    "module m (input logic [1:0] x, output logic y);\n  always_comb begin\n    case (x)\n      `include \"items.svh\"\n    endcase\n  end\nendmodule\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := workspace.Config{Filelists: []string{"top.f"}}
	s := newTestServer()
	s.cfg = cfg
	rescans := make(chan struct{}, 10)
	s.includerDebounce = 20 * time.Millisecond
	s.includerDone = func() { rescans <- struct{}{} }
	d := workspace.NewFilelistDiscoverer(workspace.Root{Path: root}, cfg, func(string) {})
	s.rebuildIndex(context.Background(), d, nil)
	header := pathToURI(filepath.Join(root, "items.svh"))
	settle := func(when string) {
		t.Helper()
		select {
		case <-rescans:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the includer was not scanned again", when)
		}
		select {
		case <-rescans:
			t.Errorf("%s: the includer was scanned more than once", when)
		case <-time.After(100 * time.Millisecond):
		}
	}
	check := func(when string, wantErr bool) {
		t.Helper()
		if got := s.index.Diagnostics(header); (len(got) > 0) != wantErr {
			t.Errorf("%s: items.svh diagnostics %+v", when, got)
		}
	}
	check("indexed", false)

	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI: protocol.DocumentUri(header), LanguageID: "systemverilog", Version: 1, Text: items,
	}}); err != nil {
		t.Fatal(err)
	}
	check("opened", false)
	change := func(version int32, text string) {
		t.Helper()
		if err := s.TextDocumentDidChange(nil, &protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: protocol.DocumentUri(header)}, Version: version},
			ContentChanges: []any{protocol.TextDocumentContentChangeEventWhole{Text: text}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	change(2, items+"// typing\n")
	change(3, "2'd0: y =\n")
	change(4, "2'd0: y = ;\ndefault: y = 1'b1;\n")
	settle("broken")
	check("broken", true)
	change(5, items)
	settle("fixed")
	check("fixed", false)
	change(6, "2'd0: y = ;\n")
	if err := s.TextDocumentDidClose(nil, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentUri(header)},
	}); err != nil {
		t.Fatal(err)
	}
	check("closed unsaved", false)
}

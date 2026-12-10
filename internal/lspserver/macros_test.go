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

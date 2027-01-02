package lspserver

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// reopenServer is a server holding path, written to disk with text, open in
// the editor, and with nothing left marked for the semantic pass. No client
// is attached, so no pass runs and what the handlers mark stays visible.
func reopenServer(t *testing.T, text string) (s *Server, path, uri string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "top.sv")
	writeFileT(t, path, text)
	uri = pathToURI(path)
	s = newTestServer()
	openText(t, s, uri, text)
	clearDirty(s)
	return s, path, uri
}

func clearDirty(s *Server) {
	s.mu.Lock()
	clear(s.semDirty)
	s.mu.Unlock()
}

func dirty(s *Server, uri string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.semDirty[uri]
}

func closeDoc(t *testing.T, s *Server, uri string) {
	t.Helper()
	if err := s.TextDocumentDidClose(nil, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	}); err != nil {
		t.Fatal(err)
	}
}

// Closing and reopening a file whose text is as it was scanned changes
// nothing, so the tree generation stays put and no semantic pass is asked
// for: a new generation would elaborate the whole design again.
func TestUnchangedCloseAndReopenKeepGeneration(t *testing.T) {
	const text = "module top;\n  logic a;\nendmodule\n"
	s, _, uri := reopenServer(t, text)
	gen := s.index.ASTGeneration()

	closeDoc(t, s, uri)
	if got := s.index.ASTGeneration(); got != gen {
		t.Errorf("closing an unedited file moved the generation from %d to %d", gen, got)
	}
	if dirty(s, uri) {
		t.Error("closing an unedited file asked for a semantic pass")
	}

	openText(t, s, uri, text)
	if got := s.index.ASTGeneration(); got != gen {
		t.Errorf("reopening unchanged text moved the generation from %d to %d", gen, got)
	}
	if dirty(s, uri) {
		t.Error("reopening unchanged text asked for a semantic pass")
	}
}

func TestReopenWithDifferentTextRescans(t *testing.T) {
	s, _, uri := reopenServer(t, "module top;\n  logic a;\nendmodule\n")
	closeDoc(t, s, uri)
	gen := s.index.ASTGeneration()

	openText(t, s, uri, "module top;\n  logic reopened_only;\nendmodule\n")
	if got := s.index.ASTGeneration(); got == gen {
		t.Error("reopening with different text left the generation as it was")
	}
	if !dirty(s, uri) {
		t.Error("reopening with different text asked for no semantic pass")
	}
	if _, ok := s.index.Lookup("reopened_only"); !ok {
		t.Error("the reopened text was not indexed")
	}
}

func TestCloseWithUnsavedEditsRescansFromDisk(t *testing.T) {
	s, _, uri := reopenServer(t, "module top;\n  logic disk_only;\nendmodule\n")
	if err := s.TextDocumentDidChange(nil, &protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri}, Version: 2},
		ContentChanges: []any{protocol.TextDocumentContentChangeEventWhole{Text: "module top;\n  logic buffer_only;\nendmodule\n"}},
	}); err != nil {
		t.Fatal(err)
	}
	clearDirty(s)
	gen := s.index.ASTGeneration()

	closeDoc(t, s, uri)
	if got := s.index.ASTGeneration(); got == gen {
		t.Error("closing with unsaved edits left the generation as it was")
	}
	if !dirty(s, uri) {
		t.Error("closing with unsaved edits asked for no semantic pass")
	}
	if _, ok := s.index.Lookup("disk_only"); !ok {
		t.Error("the file was not scanned again from disk")
	}
	if _, ok := s.index.Lookup("buffer_only"); ok {
		t.Error("the discarded edit is still indexed")
	}
}

// The same text scanned under other `+define+`s means something else, so a
// reopen after the defines change scans it again.
func TestReopenAfterDefinesChangeRescans(t *testing.T) {
	const text = "`ifdef FAST\nmodule fast_top; endmodule\n`else\nmodule slow_top; endmodule\n`endif\n"
	s, _, uri := reopenServer(t, text)
	closeDoc(t, s, uri)
	if _, ok := s.index.Lookup("slow_top"); !ok {
		t.Fatal("expected slow_top without FAST defined")
	}

	s.index.SetInitialMacros(map[string]string{"FAST": ""})
	openText(t, s, uri, text)
	if _, ok := s.index.Lookup("fast_top"); !ok {
		t.Error("the reopened file was not scanned under the new defines")
	}
	if !dirty(s, uri) {
		t.Error("a rescan under new defines asked for no semantic pass")
	}
}

// A file is scanned with the headers it includes, so a reopen after a header
// changed scans it again, although its own text did not change.
func TestReopenAfterIncludedHeaderChangesRescans(t *testing.T) {
	const text = "`include \"defs.svh\"\nmodule top; endmodule\n"
	dir := t.TempDir()
	header := filepath.Join(dir, "defs.svh")
	writeFileT(t, header, "`define FIRST\n")
	path := filepath.Join(dir, "top.sv")
	writeFileT(t, path, text+"`ifdef SECOND\nmodule second_seen; endmodule\n`endif\n")
	uri := pathToURI(path)
	s := newTestServer()
	s.index.SetIncludeResolverFactory(newBufferedIncludeResolverFactory(nil, s.includes, s.openText))
	full := text + "`ifdef SECOND\nmodule second_seen; endmodule\n`endif\n"
	openText(t, s, uri, full)
	closeDoc(t, s, uri)
	if _, ok := s.index.Lookup("second_seen"); ok {
		t.Fatal("SECOND is not defined yet")
	}

	writeFileT(t, header, "`define FIRST\n`define SECOND\n")
	openText(t, s, uri, full)
	if _, ok := s.index.Lookup("second_seen"); !ok {
		t.Error("the reopened file was not scanned with the changed header")
	}
}

// filelistServer indexes the files of a filelist workspace written to root,
// whose filelist is top.f. Rebuilding with the discoverer it returns reads
// top.f again, as the watcher does after an edit.
func filelistServer(t *testing.T, cfg workspace.Config, files map[string]string) (s *Server, d workspace.Discoverer, prev map[string]bool, uri func(string) string) {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		writeFileT(t, filepath.Join(root, name), text)
	}
	cfg.Filelists = []string{"top.f"}
	s = newTestServer()
	s.cfg = cfg
	d = workspace.NewFilelistDiscoverer(workspace.Root{Path: root}, cfg, func(string) {})
	_, prev = s.rebuildIndex(context.Background(), d, nil)
	return s, d, prev, func(name string) string { return pathToURI(filepath.Join(root, name)) }
}

// A header that two files of the unit include holds what the later scan of
// either wrote. Once the second includer has written it, the header's own
// last scan no longer stands for its entries, so opening it scans it again
// in place in its first includer, as it did before the shortcut.
func TestReopenHeaderWrittenByAnotherIncluderRescans(t *testing.T) {
	const header = "`ifdef B_SIDE\npackage from_b; endpackage\n`else\npackage from_a; endpackage\n`endif\n"
	const b = "`define B_SIDE\n`include \"h.svh\"\n`undef B_SIDE\nmodule b; endmodule\n"
	s, _, _, uri := filelistServer(t, workspace.Config{}, map[string]string{
		"top.f": "+incdir+.\na.sv\nb.sv\n",
		"a.sv":  "`include \"h.svh\"\nmodule a; endmodule\n",
		"b.sv":  b,
		"h.svh": header,
	})
	if got := declared(s, uri("h.svh")); !slices.Equal(got, []string{"from_a"}) {
		t.Fatalf("after indexing, h.svh declares %v", got)
	}
	openText(t, s, uri("b.sv"), b+"// edited\n")
	if got := declared(s, uri("h.svh")); !slices.Equal(got, []string{"from_b"}) {
		t.Fatalf("after b.sv was scanned again, h.svh declares %v", got)
	}

	gen := s.index.ASTGeneration()
	openText(t, s, uri("h.svh"), header)
	if got := s.index.ASTGeneration(); got == gen {
		t.Error("opening the header left the generation as it was")
	}
	if got := declared(s, uri("h.svh")); !slices.Equal(got, []string{"from_a"}) {
		t.Errorf("after it was opened, h.svh declares %v, want what its first includer reads", got)
	}
}

// A file the filelist no longer names stays in the index while it is open,
// scanned under the old filelist's settings. Closing it scans it again under
// the new ones, although its text did not change. Macros are not carried, so
// only the filelist's settings tell the old scan from a new one.
func TestCloseAfterFilelistChangeRescans(t *testing.T) {
	const other = "`ifdef FAST\nmodule fast_other; endmodule\n`else\nmodule slow_other; endmodule\n`endif\n"
	off := false
	s, d, prev, uri := filelistServer(t, workspace.Config{CarryMacros: &off}, map[string]string{
		"top.f":    "a.sv\nother.sv\n",
		"a.sv":     "module a; endmodule\n",
		"other.sv": other,
	})
	openText(t, s, uri("other.sv"), other)
	if _, ok := s.index.Lookup("slow_other"); !ok {
		t.Fatal("expected slow_other without FAST defined")
	}

	top, err := uriToPath(uri("top.f"))
	if err != nil {
		t.Fatal(err)
	}
	writeFileT(t, top, "+define+FAST\na.sv\n")
	s.rebuildIndex(context.Background(), d, prev)
	if _, ok := s.index.Lookup("slow_other"); !ok {
		t.Fatal("the open file was dropped or scanned again by the rebuild")
	}

	clearDirty(s)
	closeDoc(t, s, uri("other.sv"))
	if _, ok := s.index.Lookup("fast_other"); !ok {
		t.Error("the closed file was not scanned under the new filelist")
	}
	if !dirty(s, uri("other.sv")) {
		t.Error("a rescan under the new filelist asked for no semantic pass")
	}
}

// A workspace re-read can scan every includer with an unsaved header.
// Each file undefines EXTRA so it can only come from its own include.
func TestCloseUnsavedHeaderRescansAllIncluders(t *testing.T) {
	off := false
	t.Run("unit", func(t *testing.T) { checkDiscardIncluders(t, workspace.Config{}) })
	t.Run("separate", func(t *testing.T) { checkDiscardIncluders(t, workspace.Config{CarryMacros: &off}) })
}

func checkDiscardIncluders(t *testing.T, cfg workspace.Config) {
	const b = "`include \"defs.svh\"\n`ifdef EXTRA\nmodule extra_b; endmodule\n`endif\n`undef EXTRA\n"
	s, d, prev, uri := filelistServer(t, cfg, map[string]string{
		"top.f":    "+incdir+.\na.sv\nb.sv\nc.sv\n",
		"defs.svh": "",
		"wrap.svh": "`include \"defs.svh\"\n",
		"a.sv":     "`include \"defs.svh\"\n`ifdef EXTRA\nmodule extra_a; endmodule\n`endif\n`undef EXTRA\n",
		"b.sv":     b,
		"c.sv":     "`include \"wrap.svh\"\n`ifdef EXTRA\nmodule extra_c; endmodule\n`endif\n`undef EXTRA\n",
	})
	openText(t, s, uri("defs.svh"), "`define EXTRA\n")
	openText(t, s, uri("b.sv"), b+"module buffer_only; endmodule\n")
	s.rebuildIndex(t.Context(), d, prev)
	names := []string{"extra_a", "extra_b", "extra_c"}
	for _, name := range names {
		if _, ok := s.index.Lookup(name); !ok {
			t.Fatalf("%s missing with the unsaved header", name)
		}
	}

	closeDoc(t, s, uri("defs.svh"))
	waitDiscards(t, s)
	if _, ok := s.index.Lookup("buffer_only"); !ok {
		t.Error("rescanning b.sv lost its unsaved changes")
	}
	for _, name := range names {
		if _, ok := s.index.Lookup(name); ok {
			t.Errorf("%s still declared after discarding the header edit", name)
		}
	}
}

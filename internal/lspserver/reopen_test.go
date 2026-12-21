package lspserver

import (
	"path/filepath"
	"testing"

	protocol "github.com/tliron/glsp/protocol_3_16"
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

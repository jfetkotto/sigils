package lspserver

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tliron/glsp"
	protocol "github.com/tliron/glsp/protocol_3_16"
)

// capturingNotify returns a glsp.NotifyFunc that appends every call's
// method/params onto notified for later inspection.
func capturingNotify(notified *[]struct {
	method string
	params any
}) func(method string, params any) {
	return func(method string, params any) {
		*notified = append(*notified, struct {
			method string
			params any
		}{method, params})
	}
}

func TestPublishDiagnosticsSendsOneNotificationPerURI(t *testing.T) {
	var notified []struct {
		method string
		params any
	}
	s := newTestServer()
	s.setNotify(capturingNotify(&notified))
	s.index.SetFile("file:///a.sv", "42;\nmodule top; endmodule\n")
	s.index.SetFile("file:///b.sv", "module clean; endmodule\n")

	s.index.SetFile("file:///c.sv", "42;\nmodule other; endmodule\n")

	// b.sv is clean and has never been published, so the client has
	// nothing to clear for it and it gets no notification at all.
	s.publishDiagnostics([]string{"file:///a.sv", "file:///b.sv", "file:///c.sv"})

	if len(notified) != 2 {
		t.Fatalf("expected 2 notifications, got %d: %+v", len(notified), notified)
	}
	for _, n := range notified {
		if n.method != "textDocument/publishDiagnostics" {
			t.Fatalf("unexpected method %q", n.method)
		}
	}

	params, ok := notified[0].params.(protocol.PublishDiagnosticsParams)
	if !ok || params.URI != "file:///a.sv" {
		t.Fatalf("unexpected first notification: %+v", notified[0])
	}
	if len(params.Diagnostics) == 0 {
		t.Fatalf("expected a.sv's malformed '42;' to produce at least one diagnostic")
	}
	if *params.Diagnostics[0].Severity != protocol.DiagnosticSeverityError {
		t.Fatalf("expected DiagnosticSeverityError, got %v", *params.Diagnostics[0].Severity)
	}

	params2, ok := notified[1].params.(protocol.PublishDiagnosticsParams)
	if !ok || params2.URI != "file:///c.sv" {
		t.Fatalf("unexpected second notification: %+v", notified[1])
	}
}

// A clean file costs no notification until it has errors, gets an empty
// list once they are fixed (clearing the editor's squiggles), and is then
// forgotten again.
func TestPublishDiagnosticsClearsFixedErrorsThenForgetsTheURI(t *testing.T) {
	var notified []struct {
		method string
		params any
	}
	s := newTestServer()
	s.setNotify(capturingNotify(&notified))
	const uri = "file:///a.sv"
	publish := func(text string) {
		s.publishDiagnostics(s.index.SetFile(uri, text))
	}

	publish("module top; endmodule\n")
	if len(notified) != 0 {
		t.Fatalf("a clean, never-published file was sent %+v", notified)
	}

	publish("42;\nmodule top; endmodule\n")
	if len(notified) != 1 || len(notified[0].params.(protocol.PublishDiagnosticsParams).Diagnostics) == 0 {
		t.Fatalf("expected one notification carrying the new error, got %+v", notified)
	}

	publish("module top; endmodule\n")
	if len(notified) != 2 || len(notified[1].params.(protocol.PublishDiagnosticsParams).Diagnostics) != 0 {
		t.Fatalf("expected an empty list clearing the fixed error, got %+v", notified)
	}
	if _, ok := s.published[uri]; ok {
		t.Fatalf("a URI with no diagnostics left is still recorded in published")
	}

	publish("module top; endmodule\n")
	if len(notified) != 2 {
		t.Fatalf("an unchanged clean file was published again: %+v", notified[2:])
	}
}

func TestPublishDiagnosticsSkipsNonFilePseudoURI(t *testing.T) {
	var notified []struct {
		method string
		params any
	}
	s := newTestServer()
	s.setNotify(capturingNotify(&notified))

	// A malformed +define+ value (an unterminated string literal) produces
	// a lexer error attributed to svparse's own pseudo-file
	// "<command-line>" (preprocessor.initialMacroFile), not a real
	// file:// URI -- see SetFile/diagnosticsByFile in internal/sv.
	s.index.SetInitialMacros(map[string]string{"FOO": "\"unterminated"})
	touched := s.index.SetFile("file:///a.sv", "42;\nmodule top; endmodule\n")

	foundPseudoURI := false
	for _, uri := range touched {
		if uri == "<command-line>" {
			foundPseudoURI = true
		}
	}
	if !foundPseudoURI {
		t.Fatalf("expected SetFile's touchedURIs to include the pseudo-file, got %+v", touched)
	}

	s.publishDiagnostics(touched)

	for _, n := range notified {
		if params, ok := n.params.(protocol.PublishDiagnosticsParams); ok && params.URI == "<command-line>" {
			t.Fatalf("expected no publishDiagnostics notification for the non-file pseudo-URI, got %+v", params)
		}
	}
	foundRealFile := false
	for _, n := range notified {
		if params, ok := n.params.(protocol.PublishDiagnosticsParams); ok && params.URI == "file:///a.sv" {
			foundRealFile = true
		}
	}
	if !foundRealFile {
		t.Fatalf("expected a notification for the real file:///a.sv URI, got %+v", notified)
	}
}

func TestPublishDiagnosticsNoOpBeforeNotifyIsSet(t *testing.T) {
	s := newTestServer()
	s.index.SetFile("file:///a.sv", "42;\nmodule top; endmodule\n")
	// setNotify never called -- must not panic.
	s.publishDiagnostics([]string{"file:///a.sv"})
}

// Initialize keeps the context's Notify for publishing. Its first reading of
// the workspace holds syntax errors until it has set up the include
// directories, so the notification is waited for: it comes once that reading
// has ended, from the indexing goroutine.
func TestInitializeCapturesNotifyFromRealContext(t *testing.T) {
	s := newTestServer()
	methods := make(chan string, 16)
	var mu sync.Mutex
	var uris []string
	glspCtx := &glsp.Context{Notify: func(method string, params any) {
		if p, ok := params.(protocol.PublishDiagnosticsParams); ok {
			mu.Lock()
			uris = append(uris, p.URI)
			mu.Unlock()
		}
		select {
		case methods <- method:
		default:
		}
	}}

	t.Cleanup(func() { _ = s.Shutdown(nil) }) // stop the background indexer and watcher
	if _, err := s.Initialize(glspCtx, &protocol.InitializeParams{}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	s.index.SetFile("file:///a.sv", "42;\nmodule top; endmodule\n")
	s.publishDiagnostics([]string{"file:///a.sv"})

	select {
	case method := <-methods:
		mu.Lock()
		defer mu.Unlock()
		if method != "textDocument/publishDiagnostics" || !slices.Equal(uris, []string{"file:///a.sv"}) {
			t.Fatalf("expected Initialize to wire a working notify func, got %s for %v", method, uris)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected Initialize to wire a working notify func, got nothing")
	}
}

func TestTextDocumentDidOpenPublishesDiagnostics(t *testing.T) {
	s := newTestServer()
	var notified []struct {
		method string
		params any
	}
	s.setNotify(capturingNotify(&notified))

	err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: "42;\nmodule top; endmodule\n",
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentDidOpen: %v", err)
	}

	if len(notified) != 1 {
		t.Fatalf("expected 1 publishDiagnostics notification, got %+v", notified)
	}
	params, ok := notified[0].params.(protocol.PublishDiagnosticsParams)
	if !ok || params.URI != "file:///a.sv" || len(params.Diagnostics) == 0 {
		t.Fatalf("unexpected notification: %+v", notified[0])
	}
}

func TestTextDocumentDidChangePublishesDiagnostics(t *testing.T) {
	s := newTestServer()
	var notified []struct {
		method string
		params any
	}
	s.setNotify(capturingNotify(&notified))

	if err := s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI: "file:///a.sv", LanguageID: "systemverilog", Version: 1, Text: "module top; endmodule\n",
		},
	}); err != nil {
		t.Fatalf("TextDocumentDidOpen: %v", err)
	}
	notified = nil // discard the didOpen notification, only care about didChange's

	err := s.TextDocumentDidChange(nil, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: "file:///a.sv"}, Version: 2},
		ContentChanges: []any{
			protocol.TextDocumentContentChangeEventWhole{Text: "42;\nmodule top; endmodule\n"},
		},
	})
	if err != nil {
		t.Fatalf("TextDocumentDidChange: %v", err)
	}

	if len(notified) != 1 {
		t.Fatalf("expected 1 publishDiagnostics notification, got %+v", notified)
	}
	params, ok := notified[0].params.(protocol.PublishDiagnosticsParams)
	if !ok || params.URI != "file:///a.sv" || len(params.Diagnostics) == 0 {
		t.Fatalf("unexpected notification: %+v", notified[0])
	}
}

func TestInitializeToleratesNilContext(t *testing.T) {
	// Several existing tests call Initialize(nil, ...) -- must not panic,
	// and publishDiagnostics afterward must stay a no-op.
	s := newTestServer()
	t.Cleanup(func() { _ = s.Shutdown(nil) }) // stop the background indexer and watcher
	if _, err := s.Initialize(nil, &protocol.InitializeParams{}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	s.index.SetFile("file:///a.sv", "42;\nmodule top; endmodule\n")
	s.publishDiagnostics([]string{"file:///a.sv"}) // must not panic
}

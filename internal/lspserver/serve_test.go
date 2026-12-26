package lspserver

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sourcegraph/jsonrpc2"
	"github.com/tliron/glsp"
	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/semantic"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// scripted is a handler whose hovers block until released, recording what was
// handled and in what order.
type scripted struct {
	events  chan string
	release chan struct{}
}

func (h scripted) Handle(c *glsp.Context) (any, bool, bool, error) {
	h.events <- "start " + c.Method
	if c.Method == "textDocument/hover" {
		<-h.release
		h.events <- "end " + c.Method
	}
	return nil, true, true, nil
}

// Requests run together; an edit waits for those sent before it, and one sent
// after the edit waits for the edit.
func TestServeHoldsEditsForEarlierRequests(t *testing.T) {
	h := scripted{make(chan string, 16), make(chan struct{})}
	client, server := net.Pipe()
	served := make(chan struct{})
	go func() { Serve(h, server); close(served) }()
	ctx := context.Background()
	conn := jsonrpc2.NewConn(ctx, jsonrpc2.NewBufferedStream(client, jsonrpc2.VSCodeObjectCodec{}),
		jsonrpc2.HandlerWithError(func(context.Context, *jsonrpc2.Conn, *jsonrpc2.Request) (any, error) { return nil, nil }))
	next := func(want string) {
		t.Helper()
		select {
		case got := <-h.events:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("nothing happened, want %q", want)
		}
	}
	quiet := func() {
		t.Helper()
		select {
		case got := <-h.events:
			t.Fatalf("%q while requests were running", got)
		case <-time.After(50 * time.Millisecond):
		}
	}
	var calls []jsonrpc2.Waiter
	call := func(method string) {
		t.Helper()
		w, err := conn.DispatchCall(ctx, method, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		calls = append(calls, w)
	}
	call("textDocument/hover")
	next("start textDocument/hover")
	call("textDocument/hover") // runs although the first has not ended
	next("start textDocument/hover")
	// Writing to a pipe blocks until read, which the waiting server won't do.
	sent := make(chan error, 1)
	go func() {
		err := conn.Notify(ctx, "textDocument/didChange", struct{}{})
		if err == nil {
			err = conn.Notify(ctx, "textDocument/didSave", struct{}{})
		}
		sent <- err
	}()
	quiet()
	h.release <- struct{}{}
	next("end textDocument/hover")
	quiet() // one is still running
	h.release <- struct{}{}
	next("end textDocument/hover")
	next("start textDocument/didChange")
	next("start textDocument/didSave")
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	for _, w := range calls {
		if err := w.Wait(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	<-served
}

// The reading requests run at once with one another, with edits and with the
// diagnostics pass; for -race.
func TestRequestsAtOnceWithEdits(t *testing.T) {
	const uri = "file:///t.sv"
	const text = `package p; typedef struct packed { logic [7:0] a; } s_t; localparam int N = 4; endpackage
module m import p::*; (input logic a, output logic b); s_t s; logic [N-1:0] v;
  assign b = a; assign v = s.a;
endmodule
` + "`define REG(n) logic n``_q;\nmodule r; `REG(foo) endmodule\n"
	h := newSemanticHarness(t)
	s := h.s
	h.done = make(chan struct{}, 10000)
	// Passes after the first are scoped.
	s.semScopedAfter = 0
	openText(t, s, uri, text)
	at := protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}, Position: protocol.Position{Line: 2, Character: 13}}
	doc := at.TextDocument
	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 150 {
				f()
			}
		}()
	}
	run(func() { _, _ = s.TextDocumentHover(nil, &protocol.HoverParams{TextDocumentPositionParams: at}) })
	run(func() {
		_, _ = s.TextDocumentDefinition(nil, &protocol.DefinitionParams{TextDocumentPositionParams: at})
	})
	run(func() {
		_, _ = s.TextDocumentReferences(nil, &protocol.ReferenceParams{TextDocumentPositionParams: at})
	})
	run(func() {
		_, _ = s.TextDocumentDocumentHighlight(nil, &protocol.DocumentHighlightParams{TextDocumentPositionParams: at})
	})
	run(func() {
		_, _ = s.TextDocumentSemanticTokensFull(nil, &protocol.SemanticTokensParams{TextDocument: doc})
	})
	run(func() { _, _ = s.TextDocumentDocumentSymbol(nil, &protocol.DocumentSymbolParams{TextDocument: doc}) })
	run(func() { _, _ = s.TextDocumentFoldingRange(nil, &protocol.FoldingRangeParams{TextDocument: doc}) })
	run(func() {
		_, _ = s.TextDocumentCompletion(nil, &protocol.CompletionParams{TextDocumentPositionParams: at})
	})
	run(func() {
		_, _ = s.TextDocumentSignatureHelp(nil, &protocol.SignatureHelpParams{TextDocumentPositionParams: at})
	})
	run(func() {
		_, _ = s.TextDocumentRename(nil, &protocol.RenameParams{TextDocumentPositionParams: at, NewName: "z"})
	})
	// A rename at a pasted macro argument expands the file again.
	run(func() {
		pos := at
		pos.Position = protocol.Position{Line: 5, Character: 17}
		_, err := s.TextDocumentRename(nil, &protocol.RenameParams{TextDocumentPositionParams: pos, NewName: "z"})
		if err == nil {
			t.Error("a rename at a pasted argument was not refused")
		}
	})
	run(func() { _, _ = s.WorkspaceSymbol(nil, &protocol.WorkspaceSymbolParams{Query: "m"}) })
	n := 0
	run(func() {
		n++
		_ = s.TextDocumentDidChange(nil, &protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: doc, Version: protocol.Integer(n + 1)},
			ContentChanges: []any{protocol.TextDocumentContentChangeEventWhole{Text: text + fmt.Sprintf("// %d\n", n)}},
		})
	})
	// The workspace is reread meanwhile, as after a filelist edit: the
	// diagnostics pass is held back and let go again. The first reading also
	// holds syntax errors back until its configuration is in place. Every
	// other reading counts as changing more than bootstrapFiles files, so its
	// pass answers for the open documents and then runs the full pass at once.
	many := make([]string, bootstrapFiles+1)
	for i := range many {
		many[i] = fmt.Sprintf("file:///many%03d.sv", i)
	}
	reads := 0
	run(func() {
		reads++
		s.holdSyntax()
		s.beginIndexing()
		s.publishDiagnostics(s.index.SetFile("file:///other.sv", fmt.Sprintf("module other; // %d\nendmodule\n", reads)))
		if reads%2 == 0 {
			s.markDirty(many)
		}
		s.configureSyntax()
		s.releaseSyntax(nil)
		s.endIndexing()
		if reads%2 == 0 {
			s.refreshSemantic() // as the debounce timer would, which the edits keep putting off
		}
	})
	// The full pass's timer fires meanwhile, and the full pass that follows
	// the open documents' runs (edits mostly cancel the pass before it).
	run(func() {
		s.mu.Lock()
		s.semForceFull = true
		s.mu.Unlock()
		s.refreshSemantic()
	})
	run(func() { s.refreshFull(true) })
	// The time limit changes, sometimes to one that gives up nearly every
	// pass, with its notice.
	limits := 0
	run(func() {
		limits++
		if limits%2 == 0 {
			s.sem.SetPassLimits(semantic.PassLimits{Notice: time.Microsecond, Slow: s.slowPass, Abandon: 50 * time.Microsecond})
		} else {
			s.setPassLimit(workspace.Config{})
		}
		s.gaveUp()
	})
	// A file on disk is closed and opened again, mostly as it was scanned
	// (which leaves the index alone) and sometimes with other text.
	reopenPath := filepath.Join(t.TempDir(), "reopen.sv")
	const reopenText = "module reopen;\nendmodule\n"
	writeFileT(t, reopenPath, reopenText)
	reopenURI := pathToURI(reopenPath)
	reopens := 0
	run(func() {
		reopens++
		text := reopenText
		if reopens%3 == 0 {
			text = fmt.Sprintf("module reopen; // %d\nendmodule\n", reopens)
		}
		_ = s.TextDocumentDidOpen(nil, &protocol.DidOpenTextDocumentParams{
			TextDocument: protocol.TextDocumentItem{URI: reopenURI, LanguageID: "systemverilog", Version: 1, Text: text},
		})
		_ = s.TextDocumentDidClose(nil, &protocol.DidCloseTextDocumentParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: reopenURI},
		})
	})
	wg.Wait()
	_ = s.Shutdown(nil) // while the last edits' pass runs or waits for its timer
}

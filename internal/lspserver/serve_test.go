package lspserver

import (
	"fmt"
	"sync"
	"testing"

	protocol "github.com/tliron/glsp/protocol_3_16"
)

// The reading requests run at once with one another, with edits and with the
// diagnostics pass; for -race.
func TestRequestsAtOnceWithEdits(t *testing.T) {
	const uri = "file:///t.sv"
	const text = `package p; typedef struct packed { logic [7:0] a; } s_t; localparam int N = 4; endpackage
module m import p::*; (input logic a, output logic b); s_t s; logic [N-1:0] v;
  assign b = a; assign v = s.a;
endmodule
`
	h := newSemanticHarness(t)
	s := h.s
	h.done = make(chan struct{}, 10000)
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
	run(func() { _, _ = s.WorkspaceSymbol(nil, &protocol.WorkspaceSymbolParams{Query: "m"}) })
	n := 0
	run(func() {
		n++
		_ = s.TextDocumentDidChange(nil, &protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: doc, Version: protocol.Integer(n + 1)},
			ContentChanges: []any{protocol.TextDocumentContentChangeEventWhole{Text: text + fmt.Sprintf("// %d\n", n)}},
		})
	})
	wg.Wait()
}

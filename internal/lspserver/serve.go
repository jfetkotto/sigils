package lspserver

import (
	"context"
	"io"
	"sync"

	"github.com/sourcegraph/jsonrpc2"
	"github.com/tliron/glsp"
)

// concurrent are the requests answered on goroutines of their own. Each must
// only read what the client's messages change, and must not call the client
// (the reply could not be read while a message waits for the request to end).
// A method is safe to leave out: it is then handled alone.
var concurrent = map[string]bool{
	"textDocument/hover": true, "textDocument/definition": true, "textDocument/references": true,
	"textDocument/documentHighlight": true, "textDocument/semanticTokens/full": true,
	"textDocument/documentSymbol": true, "textDocument/foldingRange": true,
	"textDocument/completion": true, "textDocument/signatureHelp": true,
	"textDocument/rename": true, "textDocument/prepareRename": true, "workspace/symbol": true,
}

// Serve runs handler over stream until it closes. It is glsp's server, which
// answers one request at a time, with the reading requests made concurrent.
func Serve(handler glsp.Handler, stream io.ReadWriteCloser) {
	conn := jsonrpc2.NewConn(context.Background(),
		jsonrpc2.NewBufferedStream(stream, jsonrpc2.VSCodeObjectCodec{}), &dispatcher{handler: handler})
	<-conn.DisconnectNotify()
}

// dispatcher runs the reading requests together, and everything else alone, in
// the order sent: an edit waits for the requests before it, so that each is
// answered from the workspace it was asked about, never a later one. A request
// reads the documents and the index several times over, so holding edits back
// is what keeps those reads in step. jsonrpc2 calls Handle from one goroutine,
// which is what makes the WaitGroup enough.
type dispatcher struct {
	handler glsp.Handler
	reading sync.WaitGroup
}

func (d *dispatcher) Handle(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) {
	h := jsonrpc2.HandlerWithError(d.handle)
	if concurrent[req.Method] && !req.Notif {
		d.reading.Add(1)
		go func() {
			defer d.reading.Done()
			h.Handle(ctx, conn, req)
		}()
		return
	}
	d.reading.Wait()
	h.Handle(ctx, conn, req)
}

func (d *dispatcher) handle(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) (any, error) {
	c := glsp.Context{
		Method: req.Method,
		Notify: func(method string, params any) { _ = conn.Notify(ctx, method, params) },
		Call:   func(method string, params any, result any) { _ = conn.Call(ctx, method, params, result) },
	}
	if req.Params != nil {
		c.Params = *req.Params
	}
	if req.Method == "exit" {
		_, _, _, _ = d.handler.Handle(&c)
		return nil, conn.Close()
	}
	result, validMethod, validParams, err := d.handler.Handle(&c)
	switch {
	case !validMethod:
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeMethodNotFound, Message: "method not supported: " + req.Method}
	case !validParams:
		e := &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidParams}
		if err != nil {
			e.Message = err.Error()
		}
		return nil, e
	case err != nil:
		return nil, &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidRequest, Message: err.Error()}
	}
	return result, nil
}

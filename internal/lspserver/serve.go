package lspserver

import (
	"context"
	"io"

	"github.com/sourcegraph/jsonrpc2"
	"github.com/tliron/glsp"
)

// concurrent are the requests answered on goroutines of their own: those that
// only read. Everything that changes state is handled where it is read, one at
// a time and in order, so a request sees at least the edits sent before it.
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
		jsonrpc2.NewBufferedStream(stream, jsonrpc2.VSCodeObjectCodec{}), dispatcher{handler})
	<-conn.DisconnectNotify()
}

type dispatcher struct{ handler glsp.Handler }

func (d dispatcher) Handle(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) {
	h := jsonrpc2.HandlerWithError(d.handle)
	if concurrent[req.Method] && !req.Notif {
		go h.Handle(ctx, conn, req)
		return
	}
	h.Handle(ctx, conn, req)
}

func (d dispatcher) handle(ctx context.Context, conn *jsonrpc2.Conn, req *jsonrpc2.Request) (any, error) {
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

package lspserver

import (
	"slices"
	"sync/atomic"
	"testing"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/semantic"
)

func TestShiftTokens(t *testing.T) {
	at := func(lines ...int) (out []semantic.SemToken) {
		for _, l := range lines {
			out = append(out, semantic.SemToken{Line: l, Length: 1})
		}
		return out
	}
	const was = "a\nb\nc\nd"
	for name, tc := range map[string]struct {
		now  string
		want []semantic.SemToken
	}{
		"unchanged":    {was, at(0, 1, 2, 3)},
		"edited line":  {"a\nbb\nc\nd", at(0, 2, 3)},
		"line added":   {"a\nb\nnew\nc\nd", at(0, 1, 3, 4)},
		"line removed": {"a\nc\nd", at(0, 1, 2)},
		"appended":     {was + "\ne", at(0, 1, 2, 3)},
		"two edits":    {"x\nb\nc\ny", nil},
		"emptied":      {"", nil},
	} {
		if got := shiftTokens(colouring{was, at(0, 1, 2, 3)}, tc.now); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// While the model is busy, highlighting is the last one, moved with the text,
// and the client is asked to request it again afterwards.
func TestHighlightingWhileTheModelIsBusy(t *testing.T) {
	const uri, text = "file:///t.sv", "module m(input a);\n  logic b;\n  assign b = a;\nendmodule\n"
	s := newTestServer()
	var hold atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	s.sem = semantic.New(func() semantic.Snapshot {
		if hold.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return semantic.Snapshot(s.index.Snapshot())
	})
	asked := make(chan string, 1)
	s.setRefresh(func(method string, _ any, _ any) { asked <- method }, true)
	openText(t, s, uri, text)
	request := func() []protocol.UInteger {
		res, err := s.TextDocumentSemanticTokensFull(nil, &protocol.SemanticTokensParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}})
		if err != nil || res == nil {
			t.Fatalf("got %+v, %v", res, err)
		}
		return res.Data
	}
	idle := request()

	hold.Store(true)
	done := make(chan struct{})
	go func() { s.sem.Diagnostics(); close(done) }()
	<-entered
	if busy := request(); len(idle) == 0 || !slices.Equal(busy, idle) {
		t.Errorf("busy %v, idle %v", busy, idle)
	}
	close(release)
	<-done

	s.askForColours()
	if got := <-asked; got != "workspace/semanticTokens/refresh" {
		t.Errorf("asked %q", got)
	}
}

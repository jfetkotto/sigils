package lspserver

import (
	"strings"

	"github.com/tliron/glsp"
	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/document"
	"github.com/jfetkotto/sigils/internal/semantic"
)

// semanticTokensLegend is the legend advertised at initialize; the integers
// in a response index into it (see semantic.TokenTypes).
func semanticTokensLegend() protocol.SemanticTokensLegend {
	return protocol.SemanticTokensLegend{TokenTypes: semantic.TokenTypes, TokenModifiers: semantic.TokenModifiers}
}

// TextDocumentSemanticTokensFull colours the names the semantic model
// resolves in the document: packages, types, parameters, ports, signals,
// functions and so on, telling apart what looks alike in text. Keywords,
// literals and comments are left to the editor's grammar.
func (s *Server) TextDocumentSemanticTokensFull(_ *glsp.Context, params *protocol.SemanticTokensParams) (*protocol.SemanticTokens, error) {
	if !s.semanticTokensEnabled() {
		return nil, nil
	}
	return &protocol.SemanticTokens{Data: encodeSemanticTokens(s.colours(params.TextDocument.URI))}, nil
}

// colouring is a document's highlighting and the text it was worked out for.
type colouring struct {
	text   string
	tokens []semantic.SemToken
}

// colours is the highlighting of uri. While the model is busy it is the last
// one, fitted to the text as it is now, and the client is asked to request it
// again once the diagnostics pass is over. An empty or failed answer would lose
// the colours on screen, and waiting would hold up the requests behind this one.
func (s *Server) colours(uri string) []semantic.SemToken {
	text, _ := s.textForURI(uri)
	tokens, ok := s.sem.TrySemanticTokens(uri)
	if !ok {
		s.tokMu.Lock()
		last, have := s.coloured[uri]
		s.tokMu.Unlock()
		// With nothing to show and no way to ask for another request, wait.
		if have || s.canRefreshColours() {
			s.tokMu.Lock()
			s.colourBehind = true
			s.tokMu.Unlock()
			return shiftTokens(last, text)
		}
		tokens = s.sem.SemanticTokens(uri)
	}
	if _, open := s.docs.Get(document.URI(uri)); open {
		s.tokMu.Lock()
		if s.coloured == nil {
			s.coloured = map[string]colouring{}
		}
		s.coloured[uri] = colouring{text, tokens}
		s.tokMu.Unlock()
	}
	return tokens
}

// shiftTokens fits last to text: tokens on the lines before the first change
// stay, those after the last change move with their lines, and those on the
// lines between are dropped.
func shiftTokens(last colouring, text string) []semantic.SemToken {
	was, now := strings.Split(last.text, "\n"), strings.Split(text, "\n")
	shorter := min(len(was), len(now))
	head := 0
	for head < shorter && was[head] == now[head] {
		head++
	}
	tail := 0
	for tail < shorter-head && was[len(was)-1-tail] == now[len(now)-1-tail] {
		tail++
	}
	var out []semantic.SemToken
	for _, t := range last.tokens {
		switch {
		case t.Line < head:
		case t.Line >= len(was)-tail:
			t.Line += len(now) - len(was)
		default:
			continue
		}
		out = append(out, t)
	}
	return out
}

func clientRefreshesColours(params *protocol.InitializeParams) bool {
	w := params.Capabilities.Workspace
	return w != nil && w.SemanticTokens != nil && w.SemanticTokens.RefreshSupport != nil && *w.SemanticTokens.RefreshSupport
}

func (s *Server) setRefresh(call glsp.CallFunc, supported bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call, s.refreshColours = call, supported
}

func (s *Server) canRefreshColours() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refreshColours && s.call != nil
}

// askForColours asks the client to request highlighting again, if it was last
// answered from an old one.
func (s *Server) askForColours() {
	s.tokMu.Lock()
	behind := s.colourBehind
	s.colourBehind = false
	s.tokMu.Unlock()
	if !behind || !s.canRefreshColours() {
		return
	}
	s.mu.Lock()
	call := s.call
	s.mu.Unlock()
	// The call waits for the client's reply.
	go call(string(protocol.MethodWorkspaceSemanticTokensRefresh), nil, new(any))
}

func (s *Server) semanticTokensEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.SemanticTokensEnabled()
}

// encodeSemanticTokens packs tokens into the protocol's relative form: five
// integers per token, the position relative to the previous token (LSP 3.16,
// textDocument/semanticTokens).
func encodeSemanticTokens(tokens []semantic.SemToken) []protocol.UInteger {
	data := make([]protocol.UInteger, 0, 5*len(tokens))
	prevLine, prevChar := 0, 0
	for _, t := range tokens {
		deltaLine := t.Line - prevLine
		deltaChar := t.Character
		if deltaLine == 0 {
			deltaChar = t.Character - prevChar
		}
		data = append(data,
			protocol.UInteger(deltaLine), protocol.UInteger(deltaChar),
			protocol.UInteger(t.Length), protocol.UInteger(t.Type), protocol.UInteger(t.Modifiers))
		prevLine, prevChar = t.Line, t.Character
	}
	return data
}

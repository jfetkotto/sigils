package lspserver

import (
	"fmt"

	"github.com/tliron/glsp"
	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/sv"
)

// TextDocumentReferences finds every occurrence relevant to the
// identifier under the cursor. With semanticNavigation on it asks the
// semantic model first (semanticReferences); otherwise, or when that has no
// answer, it uses the lexical index (see scopedOccurrences for exactly what
// "relevant" means -- workspace-wide for a module/class/etc., restricted
// to the enclosing module/interface/program when that's safe). On the lexical
// path, when IncludeDeclaration is false, occurrences that are themselves a
// declaration site of that name (anywhere within the already-computed
// result set) are filtered out.
func (s *Server) TextDocumentReferences(_ *glsp.Context, params *protocol.ReferenceParams) ([]protocol.Location, error) {
	text, ok := s.textForURI(params.TextDocument.URI)
	if !ok {
		return nil, nil
	}
	line, character := int(params.Position.Line), int(params.Position.Character)

	if locs, ok := s.semanticReferences(params.TextDocument.URI, params.Position, params.Context.IncludeDeclaration); ok {
		return locs, nil
	}
	word, start, ok := sv.WordAt(text, line, character)
	if !ok {
		return nil, nil
	}
	qualifier, hasQualifier := sv.QualifierAt(text, line, start)

	locs := s.scopedOccurrences(s.tokensFor(params.TextDocument.URI, text), text, params.TextDocument.URI, line, character, start, word, qualifier, hasQualifier)
	if params.Context.IncludeDeclaration {
		return locs, nil
	}
	declLocs, haveDecls := s.index.Lookup(word)
	return excludeDeclarationSites(locs, declLocs, haveDecls), nil
}

type occKey struct {
	uri       string
	line      int
	character int
}

func excludeDeclarationSites(locs []protocol.Location, declLocs []sv.Location, haveDecls bool) []protocol.Location {
	if !haveDecls {
		return locs
	}
	declSet := make(map[occKey]bool, len(declLocs))
	for _, d := range declLocs {
		declSet[occKey{d.URI, d.Line, d.Character}] = true
	}

	filtered := locs[:0]
	for _, l := range locs {
		key := occKey{l.URI, int(l.Range.Start.Line), int(l.Range.Start.Character)}
		if !declSet[key] {
			filtered = append(filtered, l)
		}
	}
	return filtered
}

// TextDocumentRename renames the identifier under the cursor everywhere it is
// relevant (always including declaration sites, unlike references). With
// semanticNavigation on it uses the semantic model when that resolves the name
// (semanticRenameLocations, which declines when any indexed file has a syntax
// error, the name is used in a "with" clause or a range is not exactly the
// word being renamed); otherwise it uses what
// scopedOccurrences finds. The scope restriction cuts down false
// positives for module-internal names, but class/package members and
// file-scope declarations still search the whole workspace (see
// sv.Index.ScopedOccurrences) -- most editors show the resulting
// WorkspaceEdit as a reviewable diff before applying it, which remains
// the practical safety net for those, not anything this server does.
//
// Refuses outright (no WorkspaceEdit at all) when the cursor sits on a
// reserved keyword: the occurrence index deliberately records keyword
// tokens too (see occurrencesFromSVParseTokens), and a keyword never
// resolves to a declaration, so ScopedOccurrences falls back to every raw
// textual occurrence of it workspace-wide -- without this guard, renaming
// with the cursor on, say, "module" would rewrite every occurrence of
// that word in the whole workspace. A non-keyword word that simply
// doesn't resolve to any declaration is NOT refused -- lexical,
// workspace-wide rename of such a name is existing, intentional behavior.
//
// Refuses likewise when the cursor is on a macro argument that the macro
// pastes into a longer name (sv.Index.MacroPastingWord): with "foo" in
// "`REG(foo)" the design holds "foo_q", so there is no "foo" to rename, and
// changing the argument would leave every written "foo_q" behind.
func (s *Server) TextDocumentRename(_ *glsp.Context, params *protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	if !sv.IsIdentifier(params.NewName) {
		return nil, fmt.Errorf("%q is not a valid identifier", params.NewName)
	}

	text, ok := s.textForURI(params.TextDocument.URI)
	if !ok {
		return nil, nil
	}
	line, character := int(params.Position.Line), int(params.Position.Character)

	word, start, ok := sv.WordAt(text, line, character)
	if !ok {
		return nil, nil
	}
	if sv.IsKeyword(word) {
		return nil, fmt.Errorf("cannot rename %q: it is a SystemVerilog keyword", word)
	}
	toks := s.tokensFor(params.TextDocument.URI, text)
	if macro, pasted := s.index.MacroPastingWord(params.TextDocument.URI, text, toks, line, start, word); pasted {
		return nil, fmt.Errorf("cannot rename %q: the macro %s builds a longer name from it", word, macro)
	}
	qualifier, hasQualifier := sv.QualifierAt(text, line, start)

	locs, ok := s.semanticRenameLocations(params.TextDocument.URI, params.Position, word)
	if !ok {
		locs = s.scopedOccurrences(toks, text, params.TextDocument.URI, line, character, start, word, qualifier, hasQualifier)
	}
	if len(locs) == 0 {
		return nil, nil
	}

	changes := make(map[protocol.DocumentUri][]protocol.TextEdit)
	for _, loc := range locs {
		changes[loc.URI] = append(changes[loc.URI], protocol.TextEdit{Range: loc.Range, NewText: params.NewName})
	}
	return &protocol.WorkspaceEdit{Changes: changes}, nil
}

// semanticRenameLocations answers rename from the semantic model, the same
// resolution find-references uses, so the two agree. It is used only when
// semanticNavigation is on and the model resolves the name, and it declines
// (so the lexical search answers) whenever a missed or misattributed
// reference would leave a stale name behind:
//
//   - a file did not parse cleanly, so the model may not hold all of its names;
//   - the name is written in a "with" clause somewhere, where it is looked up
//     in the object's class first (LRM 18.7) and the model's answer for it can
//     be either symbol;
//   - a location is not exactly a token spelled word, start and end, so the
//     edit would write into the middle of other text or over what follows. The
//     end matters for a name a macro pastes together (LRM 22.5.1): "foo_q" made
//     from the argument "foo" is placed at the argument but is longer than it.
//
// On top of the model's references it keeps the member selects of that name
// the model could not resolve, and for a function or task argument the sites
// that name it in a call (LRM 13.5), which the model does not record. Rename
// writes to files, so it declines rather than returning a part.
func (s *Server) semanticRenameLocations(uri string, pos protocol.Position, word string) ([]protocol.Location, bool) {
	if !s.semanticNavigation() || s.index.HasSyntaxErrors() || s.index.HasWithClauseUse(word) {
		return nil, false
	}
	line, character := int(pos.Line), int(pos.Character)
	sem, ok := s.sem.RenameLocations(uri, line, character, word)
	if !ok {
		return nil, false
	}
	locs := toProtocolLocations(sem)
	if s.sem.SymbolKindAt(uri, line, character) == "argument" {
		locs = append(locs, formatLocations(s.index.NamedCallArgumentSites(word), word)...)
	}
	texts := map[string]string{}
	seen := map[occKey]bool{}
	out := locs[:0]
	for _, l := range locs {
		key := occKey{l.URI, int(l.Range.Start.Line), int(l.Range.Start.Character)}
		if seen[key] {
			continue
		}
		seen[key] = true
		if l.Range.Start.Line != l.Range.End.Line {
			return nil, false
		}
		text, have := texts[l.URI]
		if !have {
			var found bool
			if text, found = s.textForURI(l.URI); !found {
				return nil, false
			}
			texts[l.URI] = text
		}
		got, start, found := sv.WordAt(text, int(l.Range.Start.Line), int(l.Range.Start.Character))
		if !found || got != word || start != int(l.Range.Start.Character) || start+sv.UTF16Len(got) != int(l.Range.End.Character) {
			return nil, false
		}
		out = append(out, l)
	}
	return out, true
}

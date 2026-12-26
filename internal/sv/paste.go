package sv

import (
	"slices"
	"sort"
	"strings"

	"github.com/jfetkotto/svparse/v2/preprocessor"
	svtoken "github.com/jfetkotto/svparse/v2/token"
)

// pasteProbe stands in for an argument to see what a macro makes of it. It is
// a plain identifier that no design is expected to hold.
const pasteProbe = "sigils_paste_probe_7d1c"

// MacroPastingWord reports whether the word at (line, start) of uri is written
// in an argument of a macro call that joins it to other text with a paste (two
// backticks, LRM 22.5.1), and names that macro. The name the design then holds
// is not the word, so there is nothing of that name to rename there.
//
// svparse keeps macro bodies to itself, so the answer comes from expanding the
// file, under the definitions its scan starts from, with a name found nowhere
// else in the word's place: a longer name holding it can only be a paste. That
// follows redefinitions, includes, defaults and calls passed on to other
// macros as the scan itself does. Whatever is not expanded (an unknown macro, a
// call in an inactive `ifdef branch) is not known to paste, and is reported as
// not doing so, as is a paste that only ends up inside a string or a number, or
// only in the name of an `undef.
//
// A header is expanded alone, under the macros in force at the end of the file
// that includes it (none of them when macros are not carried between files). A
// macro that file has undefined by then is therefore not seen to paste. Neither
// is one whose body tests the argument itself with `ifdef, since the probe is
// not a defined macro.
//
// toks is text already lexed. The file is expanded only for a word that is
// inside a macro call.
func (ix *Index) MacroPastingWord(uri, text string, toks Tokens, line, start int, word string) (macro string, ok bool) {
	macro, ok = enclosingMacroCall(toks, line, start, word)
	if !ok {
		return "", false
	}
	probed, ok := replaceWordAt(text, line, start, word, pasteProbe)
	if !ok {
		return "", false
	}
	resolver, opts := ix.expansionSettings(uri)
	opts.RecordReferences = true
	res := preprocessor.PreprocessDetailed(uri, probed, resolver, opts)

	// Only a name counts, by spelling and not by kind, since "$" pasted to a
	// word keeps the kind of the "$". A string holding the probe is no name.
	pasted := func(text string) bool {
		return len(text) > len(pasteProbe) && strings.Contains(text, pasteProbe) &&
			!strings.ContainsFunc(text, func(r rune) bool { return !isIdentChar(r) })
	}
	// A paste can also build the name of a macro, which is looked up and
	// leaves no name behind.
	if slices.ContainsFunc(res.References, pasted) {
		return macro, true
	}
	if slices.ContainsFunc(res.Tokens, func(t preprocessor.Token) bool { return pasted(t.Text) }) {
		return macro, true
	}
	return "", false
}

// expansionSettings is what uri is preprocessed under now, as setFileOnce has
// it. The resolver is nil when includes are not resolved.
func (ix *Index) expansionSettings(uri string) (preprocessor.IncludeResolver, preprocessor.Options) {
	ix.mu.RLock()
	factory := ix.resolverFactory
	opts := preprocessor.Options{InitialMacros: ix.initialMacros}
	header := false
	if scope, scoped := ix.scopes[uri]; scoped {
		factory, opts.InitialMacros = scope.IncludeFactory, scope.Macros
	} else {
		opts.Macros, header, _ = ix.unitStartLocked(uri)
	}
	ix.mu.RUnlock()
	if header {
		opts.Macros = opts.Macros.WithoutFile(uri)
	}
	if factory == nil {
		return nil, opts
	}
	return factory(), opts
}

// enclosingMacroCall names the innermost "`NAME(" whose list holds the
// identifier word at (line, start). An outer call cannot be the one that pastes
// it, since a paste joins only the ends of an argument.
func enclosingMacroCall(toks Tokens, line, start int, word string) (string, bool) {
	at := sort.Search(len(toks), func(i int) bool {
		return toks[i].Line > line || toks[i].Line == line && toks[i].Character >= start
	})
	if at == len(toks) || toks[at].Line != line || toks[at].Character != start ||
		toks[at].Kind != svtoken.KindIdent || toks[at].Text != word {
		return "", false
	}
	// Any closer matches any opener, as svparse counts them when it splits
	// the arguments: "(*)" opens as one token and closes with a ")".
	closed := 0
	for i := at - 1; i > 0; i-- {
		switch toks[i].Kind {
		case svtoken.KindRParen, svtoken.KindRBrace, svtoken.KindRBrack, svtoken.KindAttrClose:
			closed++
		case svtoken.KindLParen, svtoken.KindLBrace, svtoken.KindLBrack, svtoken.KindTickLBrace, svtoken.KindAttrOpen:
			if closed > 0 {
				closed--
			} else if toks[i].Kind == svtoken.KindLParen && toks[i-1].Kind == svtoken.KindDirective {
				return toks[i-1].Text, true
			}
		}
	}
	return "", false
}

// replaceWordAt is text with the word at (line, start), a UTF-16 column,
// replaced, or false if word is not there.
func replaceWordAt(text string, line, start int, word, with string) (string, bool) {
	at, ok := lineStart(text, line)
	if !ok {
		return "", false
	}
	runes, _ := lineAt(text, line)
	at += len(string(runes[:svtoken.RuneColumn(runes, start)]))
	if at > len(text) || !strings.HasPrefix(text[at:], word) {
		return "", false
	}
	return text[:at] + with + text[at+len(word):], true
}

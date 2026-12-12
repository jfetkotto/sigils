package sv

import (
	"github.com/jfetkotto/svparse/v2/lexer"
	"github.com/jfetkotto/svparse/v2/preprocessor"
)

// Short forms of what the server calls, for tests that start from text.

// Scan is scan with only the initial macros as preprocessor options.
func Scan(uri, text string, resolver IncludeResolver, initialMacros map[string]string) ScanResult {
	return scan(uri, text, resolver, preprocessor.Options{InitialMacros: initialMacros})
}

// ScanDeclarations returns one file's own declarations.
func ScanDeclarations(uri, text string) []Declaration {
	return Scan(uri, text, nil, nil).Decls[uri]
}

// FindOccurrences returns the occurrences of name in text.
func FindOccurrences(text, name string) []Occurrence {
	lexToks, _ := lexer.Lex(text)
	var out []Occurrence
	for _, occ := range occurrencesFromSVParseTokens(lexToks) {
		if occ.Name == name {
			out = append(out, occ)
		}
	}
	return out
}

// Occurrences returns every occurrence of name in the index.
func (ix *Index) Occurrences(name string) []Location {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return ix.occurrencesLocked(name)
}

// CompleteSymbols is completion with no cursor, so nothing is out of reach.
func (ix *Index) CompleteSymbols(prefix string, limit int) ([]Symbol, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return ix.completeLocked(prefix, limit, nil)
}

func CallContextAt(text string, line, character int) (CallContext, bool) {
	return CallContextIn(Lex(text), line, character)
}

func InstantiationContextAt(text string, line, character int) (string, map[string]bool, bool) {
	return InstantiationContextIn(Lex(text), line, character)
}

func InstantiationParamContextAt(text string, line, character int) (string, map[string]bool, bool) {
	return InstantiationParamContextIn(Lex(text), line, character)
}

func InstantiationPortNameAt(text string, line int, word string, wordStart int) (string, bool) {
	return InstantiationPortNameIn(Lex(text), line, word, wordStart)
}

func InstantiationParamNameAt(text string, line int, word string, wordStart int) (string, bool) {
	return InstantiationParamNameIn(Lex(text), line, word, wordStart)
}

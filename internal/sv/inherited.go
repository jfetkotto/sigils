package sv

import (
	"maps"
	"slices"

	"github.com/jfetkotto/svparse/v2/preprocessor"
)

// A macro defined in an earlier file of the compilation unit expands to tokens
// positioned where it was defined, in a file this scan has not read. The index
// replaces a file's entries with what a scan found in it, so anything filed
// there would wipe out what that file really holds. relocateInherited moves
// such declarations and errors to where the macro was used. The syntax tree
// keeps the true positions, which the semantic model reports against.
func relocateInherited(res *ScanResult, uri string, toks []preprocessor.Token) {
	read := map[string]bool{uri: true}
	for i := range toks {
		if toks[i].MacroName == "" {
			read[toks[i].File] = true
		}
	}
	foreign := func(file string) bool { return !read[file] }

	type at struct {
		file            string
		line, character int
	}
	// uses are the places each foreign token was expanded to, in order, and
	// useOf the first use of any macro of a foreign file.
	uses := map[at][]at{}
	useOf := map[string]at{}
	for i := range toks {
		t := &toks[i]
		if t.InvokedFrom == nil || !foreign(t.File) {
			continue
		}
		o := t.InvokedFrom
		for o.InvokedFrom != nil {
			o = o.InvokedFrom
		}
		to := at{o.File, o.Line, o.Character}
		if foreign(to.file) {
			to = at{file: uri}
		}
		from := at{t.File, t.Line, t.Character}
		uses[from] = append(uses[from], to)
		if _, ok := useOf[t.File]; !ok {
			useOf[t.File] = to
		}
	}
	home := func(file string) at {
		if o, ok := useOf[file]; ok {
			return o
		}
		return at{file: uri}
	}

	for _, file := range slices.Sorted(maps.Keys(res.Diagnostics)) {
		if !foreign(file) {
			continue
		}
		for _, d := range res.Diagnostics[file] {
			to := home(file)
			if o := uses[at{file, d.Line, d.Character}]; len(o) > 0 {
				to = o[0]
			}
			d.Line, d.Character = to.line, to.character
			res.Diagnostics[to.file] = append(res.Diagnostics[to.file], d)
		}
		delete(res.Diagnostics, file)
	}

	for _, file := range slices.Sorted(maps.Keys(res.Decls)) {
		if !foreign(file) {
			continue
		}
		dest := home(file).file
		base := len(res.Decls[dest])
		// A declaration at the top of the foreign bucket is a member of
		// whatever container the macro was used in, if any.
		res.links = slices.DeleteFunc(res.links, func(l memberLink) bool {
			return l.IncludedURI == file && l.ContainerURI == dest
		})
		for i := range res.links {
			if res.links[i].IncludedURI == file {
				res.links[i].IncludedURI = dest
			}
		}
		for _, d := range res.Decls[file] {
			from := at{file, d.Line, d.Character}
			// A position with no use is that of a name given as an argument,
			// which is already where it was written.
			if o := uses[from]; len(o) > 0 {
				d.Line, d.Character = o[0].line, o[0].character
				d.EndLine, d.EndCharacter = o[0].line, o[0].character
				if len(o) > 1 {
					uses[from] = o[1:]
				}
			}
			if d.Parent >= 0 {
				d.Parent += base
			} else {
				d.Parent = enclosing(res.Decls[dest][:base], d.Line, d.Character)
			}
			res.Decls[dest] = append(res.Decls[dest], d)
		}
		for _, imp := range res.imports[file] {
			if imp.Parent >= 0 {
				imp.Parent += base
			} else {
				at := home(file)
				imp.Parent = enclosing(res.Decls[dest][:base], at.line, at.character)
			}
			res.imports[dest] = append(res.imports[dest], imp)
		}
		delete(res.Decls, file)
	}
	for file := range res.imports {
		if foreign(file) {
			delete(res.imports, file)
		}
	}
	// A connection written in a macro's body has no text at the use to point at.
	for file := range res.connections {
		if foreign(file) {
			delete(res.connections, file)
		}
	}
}

// enclosing is the index of the innermost container of decls whose body holds
// the position, or -1.
func enclosing(decls []Declaration, line, character int) int {
	found := -1
	for i, d := range decls {
		after := line > d.Line || line == d.Line && character > d.Character
		before := line < d.EndLine || line == d.EndLine && character < d.EndCharacter
		if isContainerKind(d.Kind) && after && before {
			found = i // a later one that holds it is nested in an earlier one
		}
	}
	return found
}

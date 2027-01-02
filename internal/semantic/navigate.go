package semantic

import (
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/jfetkotto/svparse/v2/ast"
	"github.com/jfetkotto/svparse/v2/sema"
)

// Location is a range in a file, zero-based, in UTF-16 units as the LSP wants.
type Location struct {
	URI                   string
	Line, Character       int
	EndLine, EndCharacter int
}

// navRef is one place a symbol is named: its declaration or a use.
type navRef struct {
	loc Location
	// sym is the thing named: a *sema.Symbol, or a *sema.Definition for a
	// module, interface, program, package or class (which the model keeps
	// in the compilation rather than as symbols).
	sym  any
	decl bool
}

// navIndex answers go-to-definition and find-references from the resolved
// names of the whole workspace. It is built when first asked for and kept for
// the generation it was built from.
type navIndex struct {
	byFile map[string][]navRef
	bySym  map[any][]navRef
	decls  map[any]Location

	// first is the symbol each place was first recorded for, and same links
	// symbols recorded for one place: text included in several files is
	// walked once per includer, giving a symbol of its own in each (LRM 22.4).
	first map[refKey]any
	same  map[any]any

	// unknownMembers are the member selects, by member name, that the model
	// could not say what they name ("h.x" with h of a type it does not know).
	// A rename must keep them, since any of them may be a use.
	unknownMembers map[string][]Location
}

// find is the representative of sym's group in same.
func (n *navIndex) find(sym any) any {
	for {
		p, ok := n.same[sym]
		if !ok || p == sym {
			return sym
		}
		sym = p
	}
}

// merge makes the references of symbols that share a place one list, so a
// name in included text answers with its uses in every includer.
func (n *navIndex) merge() {
	groups := map[any][]any{}
	for sym := range n.same {
		root := n.find(sym)
		groups[root] = append(groups[root], sym)
	}
	for root, members := range groups {
		members = append(members, root)
		var all []navRef
		dup := map[refKey]bool{}
		for _, m := range members {
			for _, r := range n.bySym[m] {
				if k := (refKey{r.loc, r.decl}); !dup[k] {
					dup[k] = true
					all = append(all, r)
				}
			}
		}
		for _, m := range members {
			n.bySym[m] = all
		}
	}
}

// Definition returns where the name at the position is declared, resolved by
// the semantic model: through scopes, imports, packages, instance ports and
// parameters, and class members, instead of by spelling. ok is false when the
// position is not on a name the model resolves.
func (s *Service) Definition(uri string, line, character int) (locs []Location, ok bool) {
	defer func() {
		if recover() != nil {
			locs, ok = nil, false
		}
	}()
	s = s.view()
	nav := s.navLocked()
	ref, found := nav.at(uri, line, character)
	if !found {
		return nil, false
	}
	loc, has := nav.decls[ref.sym]
	if !has {
		return nil, false
	}
	return []Location{loc}, true
}

// References returns every place the name at the position is used, and its
// declaration when includeDeclaration is set. Two names that are spelt alike
// but are different symbols (a local shadowing a port, the same signal name in
// two modules) are told apart.
func (s *Service) References(uri string, line, character int, includeDeclaration bool) (locs []Location, ok bool) {
	defer func() {
		if recover() != nil {
			locs, ok = nil, false
		}
	}()
	s = s.view()
	nav := s.navLocked()
	ref, found := nav.at(uri, line, character)
	if !found {
		return nil, false
	}
	for _, r := range nav.bySym[ref.sym] {
		if r.decl && !includeDeclaration {
			continue
		}
		locs = append(locs, r.loc)
	}
	slices.SortFunc(locs, compareLocations)
	return locs, len(locs) > 0
}

func compareLocations(a, b Location) int {
	switch {
	case a.URI != b.URI:
		if a.URI < b.URI {
			return -1
		}
		return 1
	case a.Line != b.Line:
		return a.Line - b.Line
	}
	return a.Character - b.Character
}

func (n *navIndex) at(uri string, line, character int) (navRef, bool) {
	for _, r := range n.byFile[uri] {
		l := r.loc
		afterStart := line > l.Line || (line == l.Line && character >= l.Character)
		beforeEnd := line < l.EndLine || (line == l.EndLine && character <= l.EndCharacter)
		if afterStart && beforeEnd {
			return r, true
		}
	}
	return navRef{}, false
}

// RenameLocations returns what a rename of the name under the cursor has to
// rewrite: the references the model resolved, with the declaration, and the
// member selects of the same name it could not resolve (see
// navIndex.unknownMembers). A struct field, a plain name the model attributes
// to another symbol and a member of another class are left out. ok is false
// when the position is not on a name the model resolves.
func (s *Service) RenameLocations(uri string, line, character int, name string) (locs []Location, ok bool) {
	defer func() {
		if recover() != nil {
			locs, ok = nil, false
		}
	}()
	s = s.view()
	nav := s.navLocked()
	ref, found := nav.at(uri, line, character)
	if !found {
		return nil, false
	}
	seen := map[Location]bool{}
	for _, r := range nav.bySym[ref.sym] {
		if !seen[r.loc] {
			seen[r.loc] = true
			locs = append(locs, r.loc)
		}
	}
	for _, l := range nav.unknownMembers[name] {
		if !seen[l] {
			seen[l] = true
			locs = append(locs, l)
		}
	}
	slices.SortFunc(locs, compareLocations)
	return locs, len(locs) > 0
}

// SymbolKindAt names the kind of the symbol the model resolves at the position
// ("argument", "variable", ...), "" when it is not a symbol or is a definition.
func (s *Service) SymbolKindAt(uri string, line, character int) string {
	s = s.view()
	ref, found := s.navLocked().at(uri, line, character)
	if !found {
		return ""
	}
	if sym, isSym := ref.sym.(*sema.Symbol); isSym {
		return sym.Kind.String()
	}
	return ""
}

// navLocked is a view's index of names, built by whoever asks first.
func (s *Service) navLocked() *navIndex {
	s.navMu.Lock()
	defer s.navMu.Unlock()
	if s.nav != nil && s.navGen == s.gen {
		return s.nav
	}
	nav := &navIndex{
		byFile: map[string][]navRef{},
		bySym:  map[any][]navRef{},
		decls:  map[any]Location{},
		first:  map[refKey]any{},
		same:   map[any]any{},

		unknownMembers: map[string][]Location{},
	}
	seen := map[refKey]bool{}
	scopes := map[*sema.Scope]bool{}
	for _, def := range s.comp.Definitions() {
		b := &navBuilder{s: s, nav: nav, seen: seen, scopes: scopes}
		if def.Decl == nil {
			continue
		}
		loc := nameLocation(def.Decl.Pos(), def.Name)
		if _, dup := nav.decls[def]; !dup {
			nav.decls[def] = loc
		}
		b.add(loc, def, true)
	}
	for _, f := range s.snapshotFiles() {
		us, _ := s.model.UnitScope(f.Path)
		b := &navBuilder{s: s, nav: nav, seen: seen, scopes: scopes}
		b.declare(us)
		ast.Walk(&navWalker{b: b, scope: us}, f)
	}
	nav.merge()
	for uri := range nav.byFile {
		refs := nav.byFile[uri]
		slices.SortFunc(refs, func(a, b navRef) int { return compareLocations(a.loc, b.loc) })
	}
	s.nav, s.navGen = nav, s.gen
	return nav
}

// snapshotFiles are the trees the current model was built from.
func (s *Service) snapshotFiles() []*ast.File {
	files := make([]*ast.File, 0, len(s.files))
	for _, f := range s.files {
		files = append(files, f)
	}
	slices.SortFunc(files, func(a, b *ast.File) int {
		switch {
		case a.Path < b.Path:
			return -1
		case a.Path > b.Path:
			return 1
		}
		return 0
	})
	return files
}

type refKey struct {
	loc  Location
	decl bool
}

type navBuilder struct {
	s      *Service
	nav    *navIndex
	seen   map[refKey]bool
	scopes map[*sema.Scope]bool
}

func (b *navBuilder) add(loc Location, sym any, decl bool) {
	if sym == nil || loc.URI == "" {
		return
	}
	key := refKey{loc, decl}
	if b.seen[key] {
		if x, y := b.nav.find(sym), b.nav.find(b.nav.first[key]); x != y {
			b.nav.same[x] = y
		}
		return
	}
	b.seen[key] = true
	b.nav.first[key] = sym
	r := navRef{loc: loc, sym: sym, decl: decl}
	b.nav.byFile[loc.URI] = append(b.nav.byFile[loc.URI], r)
	b.nav.bySym[sym] = append(b.nav.bySym[sym], r)
}

// declare records the declaration of every symbol of a scope, once.
func (b *navBuilder) declare(s *sema.Scope) {
	if s == nil || b.scopes[s] {
		return
	}
	b.scopes[s] = true
	for _, sym := range s.Symbols() {
		switch sym.Kind {
		case sema.SymBlock, sema.SymGenerateBlock:
			continue // blocks are named by their labels in the source, not declared as names
		}
		switch sym.Decl.(type) {
		case nil, *ast.GenerateFor, *ast.Foreach:
			continue // the tree has no position for the name of a loop variable
		}
		loc := nameLocation(sym.Decl.Pos(), sym.Name)
		if loc.URI == "" {
			continue
		}
		if _, dup := b.nav.decls[sym]; !dup {
			b.nav.decls[sym] = loc
		}
		b.add(loc, sym, true)
	}
}

// nameLocation is the range of a declaration's name: declarations are
// positioned at their name.
func nameLocation(p ast.Position, name string) Location {
	return Location{URI: p.File, Line: p.Line, Character: p.Character, EndLine: p.Line, EndCharacter: p.Character + utf16Len(name)}
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

type navWalker struct {
	b     *navBuilder
	scope *sema.Scope
}

func (w *navWalker) Visit(n ast.Node) ast.Visitor {
	if n == nil {
		return nil
	}
	next := w
	if sc, ok := w.b.s.model.ScopeOf(n); ok {
		w.b.declare(sc)
		next = &navWalker{b: w.b, scope: sc}
	}
	switch n := n.(type) {
	case *ast.Ident:
		if len(n.Name) > 0 && n.Name[0] != '$' {
			w.use(n.Pos(), n.Name, w.resolve(n.Name, n.Pos()))
		}
	case *ast.ScopedName:
		w.scoped(n)
	case *ast.Instantiation:
		w.instantiation(n)
	case *ast.Type:
		w.typeName(n)
	case *ast.MemberSelect:
		w.member(n)
	}
	return next
}

// member records the member name of "x.member": the class or interface member
// or hierarchical name it denotes (LRM 8.5, 23.6). A struct or union field is
// not a symbol and is left out. One the model cannot resolve is remembered
// by name (see navIndex.unknownMembers).
func (w *navWalker) member(n *ast.MemberSelect) {
	if n.Member == "" || n.MemberLine == 0 && n.MemberCharacter == 0 {
		return
	}
	sym, known := w.b.s.model.MemberSymbol(w.scope, n)
	loc := nameLocation(ast.Position{File: n.Pos().File, Line: n.MemberLine, Character: n.MemberCharacter}, n.Member)
	switch {
	case sym != nil:
		w.b.add(loc, sym, false)
	case !known && loc.URI != "":
		w.b.nav.unknownMembers[n.Member] = append(w.b.nav.unknownMembers[n.Member], loc)
	}
}

// use records a reference of length len(name) at p.
func (w *navWalker) use(p ast.Position, name string, sym any) {
	if sym == nil {
		return
	}
	w.b.add(nameLocation(p, name), sym, false)
}

// resolve finds what a plain name written at at denotes from the current
// scope: a symbol, or a definition when no scope declares it (a module,
// interface, program or package used as a name). nil if it is neither; the
// result is never a typed nil, so it can be tested against nil. The lookup is
// by position, as svparse binds the name: a typedef, class or type parameter
// declared below the reference is not yet visible there (LRM 6.18, 26.3), so
// the name goes to one further out, as the model's diagnostics have it.
func (w *navWalker) resolve(name string, at ast.Position) any {
	if sym := w.scope.LookupAt(name, at).Symbol; sym != nil {
		return sym
	}
	if def, ok := w.b.s.comp.Lookup(name); ok {
		return def
	}
	if def, ok := w.b.s.comp.Package(name); ok {
		return def
	}
	return nil
}

// scoped records the member of "pkg::name".
func (w *navWalker) scoped(e *ast.ScopedName) {
	path, ok := scopedNamePath(e)
	if !ok || len(path) < 2 {
		return
	}
	p := e.Pos() // the scope part is an Ident of its own, recorded when walked
	last := path[len(path)-1]
	if p.EndLine == p.Line && p.EndCharacter >= utf16Len(last) {
		if sym := w.scope.LookupQualifiedAt(path, p).Symbol; sym != nil {
			at := p
			at.Character = p.EndCharacter - utf16Len(last)
			w.use(at, last, sym)
		}
	}
}

// typeName records the name of a type, and the package of "pkg::name_t".
func (w *navWalker) typeName(t *ast.Type) {
	if t.Name == "" || t.Inline != nil || t.TypeRef != nil {
		return
	}
	if t.InterfacePort != "" {
		w.interfacePortType(t)
		return
	}
	if t.PackageQualifier == "" {
		w.use(t.Pos(), t.Name, w.resolve(t.Name, t.Pos()))
		return
	}
	// "pkg::name_t" is written without spaces in practice; a type spelt any
	// other way is left to the lexical lookup.
	path := strings.Split(t.PackageQualifier, "::")
	if len(path) != 1 {
		return
	}
	p := t.Pos()
	member := w.scope.LookupQualifiedAt(append(path, t.Name), p)
	// Follow the package that supplied the member. Looking up the
	// qualifier alone can fall back to a typedef below this use.
	if pkg, ok := w.b.s.comp.Package(member.Via); ok {
		w.use(p, path[0], pkg)
	} else {
		w.use(p, path[0], w.resolve(path[0], p))
	}
	if sym := member.Symbol; sym != nil {
		at := p
		at.Character += utf16Len(path[0]) + 2
		w.use(at, t.Name, sym)
	}
}

// interfacePortType records the port and the type of "typedef port.type_t
// name;", the type being the one the port's interface declares (LRM 25.10).
// Like "pkg::name_t", it is taken to be written without spaces.
func (w *navWalker) interfacePortType(t *ast.Type) {
	at := t.Pos()
	at.Character -= utf16Len(t.InterfacePort) + 1
	port := w.scope.Lookup(t.InterfacePort).Symbol
	if port == nil {
		return
	}
	w.use(at, t.InterfacePort, port)
	decl, ok := port.Decl.(*ast.Port)
	if !ok || port.Kind != sema.SymPort {
		return
	}
	def, ok := w.b.s.comp.Lookup(decl.Type.Name)
	if !ok {
		return
	}
	ds, ok := w.b.s.model.DefinitionScope(def)
	if !ok {
		return
	}
	if sym, ok := ds.Own(t.Name); ok && sym.Kind == sema.SymTypedef {
		w.use(t.Pos(), t.Name, sym)
	}
}

// scopedNamePath flattens "a::b::c" into its names.
func scopedNamePath(e ast.Expr) ([]string, bool) {
	switch e := e.(type) {
	case *ast.Ident:
		return []string{e.Name}, true
	case *ast.ScopedName:
		base, ok := scopedNamePath(e.Scope)
		if !ok {
			return nil, false
		}
		return append(base, e.Name), true
	}
	return nil, false
}

// instantiation records the module type, the named port connections and the
// named parameter overrides of an instantiation.
func (w *navWalker) instantiation(in *ast.Instantiation) {
	m := w.b.s.model
	def, ok := w.b.s.comp.Lookup(in.ModuleType)
	if !ok {
		w.use(in.Pos(), in.ModuleType, w.resolve(in.ModuleType, in.Pos()))
		return
	}
	w.use(in.Pos(), in.ModuleType, def)
	target, ok := m.DefinitionScope(def)
	if !ok {
		return
	}
	for i := range in.ParamOverrides {
		if o := &in.ParamOverrides[i]; o.Name != "" {
			if sym, found := target.Own(o.Name); found {
				w.use(o.Pos(), o.Name, sym)
			}
		}
	}
	for i := range in.Instances {
		for j := range in.Instances[i].Connections {
			if c := &in.Instances[i].Connections[j]; c.Name != "" && !c.Wildcard {
				if sym, found := target.Own(c.Name); found {
					w.use(c.Pos(), c.Name, sym)
				}
			}
		}
	}
}

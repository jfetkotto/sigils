package sv

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jfetkotto/svparse/v2/ast"
	"github.com/jfetkotto/svparse/v2/preprocessor"
)

// Location is a declaration's position, independent of any LSP protocol
// type so this package doesn't need to depend on glsp.
type Location struct {
	URI       string
	Line      int
	Character int
	Kind      Kind
	Prototype bool
}

// Symbol is a workspace-wide completion candidate: just enough to label
// and categorize it, without a specific position (unlike Location, which
// exists to jump somewhere -- a completion candidate might have several
// declaration sites, and picking one to jump to isn't the point).
type Symbol struct {
	Name string
	Kind Kind

	// ReturnType and Args are only set for a function or task (see
	// Declaration.ReturnType and Declaration.Args), so completion can show
	// its signature and insert a call with argument placeholders.
	ReturnType string
	Args       []Port
}

// SymbolLocation is a workspace symbol search result: a name, its kind,
// and where it's declared.
type SymbolLocation struct {
	Name      string
	Kind      Kind
	URI       string
	Line      int
	Character int
}

// Occurrence is a single identifier token: its text and position.
type Occurrence struct {
	Name string
	// Receiver is the identifier this occurrence was written as a field of
	// ("st_bundle" for the "ckSideband" in "st_bundle.ckSideband"), "" when
	// the occurrence isn't a "<ident>.<Name>" access at all. Recorded at
	// scan time rather than re-derived per query because the index keeps no
	// document text: filtering a workspace-wide candidate list by receiver
	// would otherwise mean re-reading every candidate's file (see
	// ScopedOccurrencesForStructField). Interned alongside Name, so a field
	// accessed hundreds of times off one receiver costs one string.
	Receiver string
	// Qualifier is the identifier this occurrence was written as a scoped
	// member of ("pa_pkg" for the "X" in "pa_pkg::X"), "" when it isn't a
	// "<ident>::<Name>" access. Recorded at scan time for the same reason
	// as Receiver: filtering a workspace-wide candidate list by qualifier
	// must not mean re-reading every candidate's file.
	Qualifier string
	// NamedArg is set when the occurrence is written "(.Name(" or
	// ", .Name(": the shape of a named port connection or of a named
	// argument in a function/task call, which the index can't otherwise
	// tell apart from an ordinary use once the text is gone.
	NamedArg bool
	// InWith is set for an identifier inside a "with" clause, whose names are
	// looked up in the object's class first (LRM 18.7).
	InWith    bool
	Line      int
	Character int
}

// ReceiverUnknown is the Receiver of a member select whose left side is not a
// plain name: "a[i].x" or "f().x".
const ReceiverUnknown = "."

// occurrence is how the index stores an Occurrence: occByName is keyed by
// the name, so the name itself isn't repeated, and Receiver, Qualifier and
// NamedArg share one field, since the token before an identifier is a "."
// after an identifier, a "::", or a "." after "(" or "," -- never more than
// one of them. That takes one occurrence from 72 bytes to 32, and the index
// holds one for every identifier token in the workspace.
type occurrence struct {
	prefix          string // the receiver or qualifier, per kind
	line, character int32
	kind            occurrenceKind
}

type occurrenceKind uint8

const (
	occPlain occurrenceKind = iota
	occReceiver
	occQualifier
	occNamedArg
	occWith // a plain identifier inside a "with" clause
)

func (o Occurrence) stored() occurrence {
	s := occurrence{line: int32(o.Line), character: int32(o.Character)}
	switch {
	case o.Receiver != "":
		s.kind, s.prefix = occReceiver, o.Receiver
	case o.Qualifier != "":
		s.kind, s.prefix = occQualifier, o.Qualifier
	case o.NamedArg:
		s.kind = occNamedArg
	case o.InWith:
		s.kind = occWith
	}
	return s
}

// receiver is Occurrence.Receiver.
func (o occurrence) receiver() string {
	if o.kind == occReceiver {
		return o.prefix
	}
	return ""
}

// qualifier is Occurrence.Qualifier.
func (o occurrence) qualifier() string {
	if o.kind == occQualifier {
		return o.prefix
	}
	return ""
}

// inWith is Occurrence.InWith for an occurrence with no receiver, qualifier or
// named-argument shape.
func (o occurrence) inWith() bool { return o.kind == occWith }

// namedArg is Occurrence.NamedArg.
func (o occurrence) namedArg() bool { return o.kind == occNamedArg }

// declRef points at one Declaration within Index.files, letting the index
// cross-reference a name to its full Declaration (including Parent, for
// walking the scope chain) without duplicating it.
type declRef struct {
	uri string
	idx int
}

// ownedLink is a memberLink plus the URI whose scan recorded it -- the
// same header included by two different files contributes one link from
// each, and rescanning one of them must retract only its own.
type ownedLink struct {
	memberLink
	owner string
}

// Index maps declaration names to their locations across a set of files,
// and supports scope-aware lookup via FindDefinition. Entries are keyed by
// URI internally so a single file's declarations can be replaced wholesale
// (SetFile) as it's edited or rescanned, without disturbing entries from
// other files.
//
// "Scope-aware" here does not mean full LRM-compliant elaboration -- see
// resolveRefsLocked's own doc comment for the precise, ordered resolution
// steps (qualified lookup, scope-chain walk, this file's own `include d
// files, then a Kind-restricted global fallback). With the semanticNavigation
// setting, internal/semantic answers definition, references and rename from
// svparse's semantic model first and this index is the fallback.
//
// Beyond declarations, Index also tracks every identifier *occurrence*
// (see Occurrence, occByName below), built by the same scan call
// SetFile already makes for declarations -- so references/rename/
// documentHighlight can query pre-built data instead of re-reading a
// file from disk and re-tokenizing it on every request. This trades
// memory (an occurrence list is much bigger than a declaration list --
// most identifiers in a file are uses, not declarations) for eliminating
// that per-request I/O and CPU cost, which is the right side of that
// tradeoff for interactive latency on a large workspace. Repeated
// identifier text within one file is interned (see
// occurrencesFromSVParseTokens) to blunt the memory cost somewhat, though
// not across files.
//
// Occurrences are bucketed name -> URI -> that file's occurrences (in
// token order), rather than one flat list per name: replacing a file's
// entries on rescan (which happens on every keystroke via didChange) must
// not touch other files' entries for the same name. With a flat list,
// removing one file's "clk" occurrences means rewriting a slice holding
// every "clk" in the workspace -- per edit, per hot name.
type Index struct {
	mu sync.RWMutex
	// unit is the compilation unit whose files share macros, or nil; onStale
	// and propagating belong with it (see unit.go).
	unit        *unit
	onStale     func()
	propagating sync.Mutex
	// files[uri] holds uri's declarations, along with the per-file lookups
	// resolution uses (see fileDecls).
	files  map[string]*fileDecls
	byName map[string][]declRef
	// names is byName's keys in sorted order, or nil until a query needs
	// it; nameChanges holds the keys one mutation added (+1) or removed
	// (-1) until syncNamesLocked applies them. See sortedNamesLocked.
	names       atomic.Pointer[[]string]
	nameChanges map[string]int
	// occByName[name][uri] holds every occurrence of name in uri.
	occByName map[string]map[string][]occurrence
	// occNamesByURI[uri] lists the distinct identifier names occurring in
	// uri, so removeLocked can clear a file's buckets in O(distinct names).
	occNamesByURI map[string][]string
	// dependsOn[uri] holds every URI uri's last scan resolved an `include
	// to (see IncludeResolver.Resolved) -- already the *full transitive*
	// set, not just direct includes, since svparse's preprocessor follows
	// an included file's own includes within the same Preprocess call,
	// feeding all of them through the same resolver instance. This is
	// what lets Dependents do a plain one-hop reverse lookup instead of a
	// transitive graph walk: if uri's content changes, every W with
	// uri somewhere in dependsOn[W] is affected, full stop -- there's no
	// deeper "W depends on X which depends on uri" case dependsOn[W]
	// wouldn't already contain directly.
	dependsOn map[string][]string

	// dependedOnBy is dependsOn inverted: which files `include each URI.
	// Without it Dependents would have to scan the whole graph, and the
	// watcher calls it once per changed file, so saving one widely
	// included header would walk every file's (transitive, so long)
	// dependency slice.
	dependedOnBy map[string]map[string]bool

	// misses[uri] holds the includes uri's last scan could not resolve, and
	// missedBy is the inverse, by missKey of the name (see MissedBy).
	misses   map[string][]IncludeMiss
	missedBy map[string]map[string]bool
	// onIncludes, if set, is told of each file whose scan changed what it
	// includes, or fails to (see OnIncludes).
	onIncludes func(uri string)
	// afterScan is for tests (see SetAfterScanHook).
	afterScan func(uri string)

	// errByURI[uri] holds every preprocessing/parsing Diagnostic from
	// uri's last scan -- see Diagnostics.
	errByURI map[string][]Diagnostic

	// importsByURI[uri] holds every import statement in uri, attributed
	// and Parent-scoped exactly like files' declarations (see scan) --
	// consulted only by lookupInImportsRefsLocked, never by name lookup,
	// completion, or hover directly (an import doesn't declare a name of
	// its own -- see importDecl's doc comment).
	importsByURI map[string][]importDecl

	// connByName[name][uri] holds every named port connection or parameter
	// override (see connectionSite) named name in uri, and
	// connNamesByURI[uri] the distinct names uri contributes -- the same
	// two-map shape occByName/occNamesByURI use, for the same reason. They
	// are consulted only for find-references/rename scoping, never by name
	// lookup, completion or hover (a connection doesn't declare a name).
	//
	// Without them connectionOccurrencesLocked would iterate every named
	// connection in the workspace, and it runs from
	// ScopedOccurrences whenever the resolved declaration is a port or
	// parameter -- so on essentially every documentHighlight inside a
	// module body. A design with 5,000 instantiations averaging 20 named
	// connections is 100k iterations per cursor move.
	connByName     map[string]map[string][]connectionSite
	connNamesByURI map[string][]string

	// memberLinksByOwner[uri] holds every cross-`include container
	// membership uri's own last scan recorded (see memberLink), keyed by
	// the scanning file because that's the unit of invalidation: a rescan
	// of uri must retract exactly the links that scan contributed, and no
	// others.
	//
	// membersOf and containerOf are the two query directions derived from
	// it, maintained together in recordMemberLinksLocked. membersOf
	// answers "which files hold this container's included members" (for
	// childRefsLocked, so Pkg::name and import Pkg::* reach them);
	// containerOf answers the inverse, "which container is this file's
	// content a member of" (for lookupInEnclosingContainersRefsLocked, so
	// a reference written inside the header can see the rest of its own
	// package).
	memberLinksByOwner map[string][]memberLink
	membersOf          map[declRef][]ownedLink
	containerOf        map[string][]ownedLink

	// contributedTo[owner] lists every URI owner's last scan wrote a
	// bucket for -- itself, plus every file it reached through an
	// `include. contributorsOf is the inverse: which owners currently
	// back each URI's buckets.
	//
	// Without this pair, SetFile could only ever write the URIs the
	// CURRENT scan produced, so a file that dropped out of a scan (an
	// `include line deleted, a conditional now excluding it) kept its
	// declarations and its diagnostics forever, and was absent from
	// touchedURIs so the server never even got the chance to clear them.
	// Same owner-keyed retraction shape as memberLinksByOwner above, for
	// the same reason: a rescan must retract exactly what that scan
	// contributed and nothing another file still backs.
	contributedTo  map[string][]string
	contributorsOf map[string]map[string]bool

	// resolverFactory, if set, builds a fresh IncludeResolver for each
	// SetFile call to resolve `include directives with -- see
	// SetIncludeResolverFactory.
	resolverFactory ResolverFactory
	// initialMacros seeds every SetFile call's preprocessing -- see
	// SetInitialMacros.
	initialMacros map[string]string
	// scopes holds the files that are scanned under macros and include
	// directories of their own, and the reference files -- see FileScope.
	scopes map[string]FileScope
	// settings counts changes to resolverFactory, initialMacros, scopes and
	// the compilation unit, so ScanIsCurrent can tell that a file's last scan
	// was made under others.
	settings uint64
	// lastScan[uri] is what uri's own last scan read (see ScanIsCurrent).
	// It goes when another file's scan writes uri's entries.
	lastScan map[string]scanInputs

	// asts[uri] is the parse tree of uri's own last scan, kept so the
	// semantic layer can analyse the workspace without parsing it a second
	// time. astGen counts changes to the set, so a consumer can tell when
	// what it built from an earlier ASTs() snapshot is stale.
	asts   map[string]*ast.File
	astGen uint64
	// directives[uri] are the lint directive comments of uri's last scan.
	directives map[string][]preprocessor.Comment
	// structure[uri] is uri's own processes and generate constructs.
	structure map[string][]Structure
}

// FileStructure returns the processes and generate constructs of uri, in
// source order. The slice is shared and must not be modified.
func (ix *Index) FileStructure(uri string) []Structure {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return ix.structure[uri]
}

// NewIndex returns an empty Index.
func NewIndex() *Index {
	return &Index{
		byName:         make(map[string][]declRef),
		files:          make(map[string]*fileDecls),
		nameChanges:    make(map[string]int),
		occByName:      make(map[string]map[string][]occurrence),
		occNamesByURI:  make(map[string][]string),
		dependsOn:      make(map[string][]string),
		misses:         make(map[string][]IncludeMiss),
		missedBy:       make(map[string]map[string]bool),
		dependedOnBy:   make(map[string]map[string]bool),
		errByURI:       make(map[string][]Diagnostic),
		importsByURI:   make(map[string][]importDecl),
		connByName:     make(map[string]map[string][]connectionSite),
		connNamesByURI: make(map[string][]string),

		memberLinksByOwner: make(map[string][]memberLink),
		contributedTo:      make(map[string][]string),
		contributorsOf:     make(map[string]map[string]bool),
		membersOf:          make(map[declRef][]ownedLink),
		containerOf:        make(map[string][]ownedLink),
		asts:               make(map[string]*ast.File),
		directives:         make(map[string][]preprocessor.Comment),
		structure:          make(map[string][]Structure),
		lastScan:           make(map[string]scanInputs),
	}
}

// Snapshot is the parse trees and lint directive comments of the workspace at
// one generation.
type Snapshot struct {
	Files      []*ast.File
	Directives []preprocessor.Comment
	Generation uint64
	// Included maps the path of each file another file includes to the files
	// that include it (leaving out those that are themselves included). Its
	// text is already in their trees (LRM 22.4), so it is analysed there, in the
	// scope it is written in.
	Included map[string][]string
}

// Snapshot returns the trees (in URI order) and directive comments of every
// scanned file. They are shared with the index and must not be modified.
func (ix *Index) Snapshot() Snapshot {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	uris := make([]string, 0, len(ix.asts))
	for uri := range ix.asts {
		if !ix.scopes[uri].Reference {
			uris = append(uris, uri)
		}
	}
	slices.Sort(uris)
	snap := Snapshot{Files: make([]*ast.File, len(uris)), Generation: ix.astGen}
	for i, uri := range uris {
		snap.Files[i] = ix.asts[uri]
		snap.Directives = append(snap.Directives, ix.directives[uri]...)
	}
	snap.Included = ix.includedLocked()
	return snap
}

// includedLocked maps each scanned file that some scanned file includes to the
// includers that are not themselves included (the files whose trees hold its
// text). A file with no such includer, as in a cycle of includes with no root,
// is not in the map and is analysed as a file of its own.
func (ix *Index) includedLocked() map[string][]string {
	// A reference file is not part of the design, so what it includes is not
	// "included" on its account.
	scanned := func(uri string) bool {
		_, ok := ix.asts[uri]
		return ok && !ix.scopes[uri].Reference
	}
	included := func(uri string) bool {
		for o := range ix.dependedOnBy[uri] {
			if scanned(o) && o != uri {
				return true
			}
		}
		return false
	}
	out := map[string][]string{}
	for uri := range ix.dependedOnBy {
		if !scanned(uri) {
			continue
		}
		for o := range ix.dependedOnBy[uri] {
			if scanned(o) && o != uri && !included(o) {
				out[uri] = append(out[uri], o)
			}
		}
		slices.Sort(out[uri])
	}
	return out
}

// ASTGeneration is the generation ASTs would return, without building the
// list.
func (ix *Index) ASTGeneration() uint64 {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return ix.astGen
}

// Diagnostics returns every preprocessing/parsing problem recorded during
// uri's last scan.
func (ix *Index) Diagnostics(uri string) []Diagnostic {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return slices.Clone(ix.errByURI[uri])
}

// NamedCallArgumentSites returns every "(.name(" or ", .name(" site that is not
// a port or parameter connection: where a call may name a function or task
// argument (LRM 13.5), which the semantic model does not record.
func (ix *Index) NamedCallArgumentSites(name string) []Location {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return ix.namedArgOccurrencesLocked("", &Declaration{}, name, "")
}

// HasWithClauseUse reports whether name is written inside a "with" clause
// anywhere in the workspace, where it is looked up in the object's class
// before the enclosing scope (LRM 18.7).
func (ix *Index) HasWithClauseUse(name string) bool {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	for _, occs := range ix.occByName[name] {
		for _, occ := range occs {
			if occ.inWith() {
				return true
			}
		}
	}
	return false
}

// HasSyntaxErrors reports whether any indexed file had a preprocessing or
// parsing problem in its last scan. A file that did not parse cleanly may be
// missing names from the tree the semantic model sees.
func (ix *Index) HasSyntaxErrors() bool {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	for _, errs := range ix.errByURI {
		if len(errs) > 0 {
			return true
		}
	}
	return false
}

// SetIncludeResolverFactory configures how SetFile resolves `include
// directives: factory is called once per SetFile call to obtain a fresh
// resolver instance (required -- see ResolverFactory's doc comment on why
// sharing one instance across calls isn't safe). A nil factory (the
// default) means `include directives aren't resolved at all -- each
// becomes a recorded, non-fatal preprocessing error rather than pulling in
// another file's content.
func (ix *Index) SetIncludeResolverFactory(factory ResolverFactory) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.resolverFactory = factory
	ix.settings++
}

// SetInitialMacros configures the object-like macros (see scan's doc
// comment) seeded into every subsequent SetFile call's preprocessing --
// the workspace's captured `+define+` entries. A nil map (the default)
// means no macros are seeded beyond whatever each file `defines itself.
func (ix *Index) SetInitialMacros(macros map[string]string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.initialMacros = macros
	ix.settings++
}

// FileScope is how one file is scanned when it is not part of the configured
// design view: the object-like macros and include resolver of the build it
// belongs to, and whether it is a reference file.
//
// A reference file is read so the names it declares resolve (goto-definition,
// hover, completion), but it is left out of Snapshot, so the semantic model,
// diagnostics, lint and elaboration never see it and its macros cannot change
// how the files of the design are read. A declaration of the same name in the
// design wins over a reference file's (see resolveRefsLocked).
type FileScope struct {
	Macros         map[string]string
	IncludeFactory ResolverFactory
	Reference      bool
}

// SetFileScope scans uri from now on under scope, until the next scope change.
func (ix *Index) SetFileScope(uri string, scope FileScope) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.scopes == nil {
		ix.scopes = map[string]FileScope{}
	}
	if ix.scopes[uri].Reference != scope.Reference {
		ix.astGen++
	}
	ix.scopes[uri] = scope
	ix.settings++
}

// ClearFileScopes forgets the scopes of all files together.
func (ix *Index) ClearFileScopes() { ix.SetFileScopes(nil) }

// SetFileScopes takes ownership of scopes in one step so Snapshot never
// sees a reference file as part of the design between two readings.
func (ix *Index) SetFileScopes(scopes map[string]FileScope) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if !sameReferences(ix.scopes, scopes) {
		ix.astGen++
	}
	ix.scopes = scopes
	ix.settings++
}

func sameReferences(a, b map[string]FileScope) bool {
	for uri, scope := range a {
		if scope.Reference && !b[uri].Reference {
			return false
		}
	}
	for uri, scope := range b {
		if scope.Reference && !a[uri].Reference {
			return false
		}
	}
	return true
}

// IsReference reports whether uri is a reference file (see FileScope).
func (ix *Index) IsReference(uri string) bool {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return ix.scopes[uri].Reference
}

// SetFile rescans text and replaces uri's entries: declarations, occurrences,
// diagnostics, the parse tree, the outline structure, lint suppression
// directives, imports, instantiation connections, member links and the
// dependency-graph entry. It bumps the tree generation for a design file,
// handles the shared unit's macros and file scope, records what the scan read
// (for ScanIsCurrent), and may call onStale. It
// returns every URI touched (own key set
// of both declsByURI and diagsByURI -- they can differ, e.g. an `include d
// file that's entirely malformed has diagnostics but no declarations),
// which the caller uses to know which URIs need textDocument/
// publishDiagnostics republished.
//
// A declaration or diagnostic reached via `include may belong to a
// different file than uri (see scan/declarationsFromAST) -- that file's
// own bucket is replaced too, but its occurrences and dependency-graph
// entry are left alone; those only ever come from that file's own direct
// SetFile call, if one happens (see internal/lspserver's watch/rebuild
// logic, which ensures one eventually does for every file discovered this
// way).
//
// A scan reads the include resolver, macros and file scopes before it runs.
// If any of them changes while it runs (the workspace's first reading sets
// them up while a document is being opened), its result is not written: the
// file is scanned again under the new settings, so a scan without them never
// replaces one with them.
func (ix *Index) SetFile(uri string, text string) (touchedURIs []string) {
	for {
		if touched, ok := ix.SetFileIf(uri, text, nil); ok {
			return touched
		}
	}
}

// SetAfterScanHook has hook called by this index's SetFile after it has scanned
// uri and before it writes the result; nil calls nothing. It exists for tests,
// which use it to order a scan against other events. It belongs to one index so
// that a test never meets the scans of another test's server.
func (ix *Index) SetAfterScanHook(hook func(uri string)) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.afterScan = hook
}

// SetFileIf lets a background scan discard stale inputs before committing.
// It reports false without writing if settings changed or current rejects
// the scan. The optional callback receives the AST generation under the
// index lock and must not call back into the index.
func (ix *Index) SetFileIf(uri, text string, current func(uint64) bool) (touchedURIs []string, written bool) {
	ix.mu.RLock()
	factory := ix.resolverFactory
	macros := ix.initialMacros
	scope, scoped := ix.scopes[uri]
	settings := ix.settings
	ix.mu.RUnlock()
	if scoped {
		factory, macros = scope.IncludeFactory, scope.Macros
	}

	var resolver IncludeResolver
	var recorder *recordingResolver
	opts := preprocessor.Options{InitialMacros: macros}
	var res ScanResult
	// inPlace is set for a header that a file of the unit includes: that
	// file's scan reads the header where it is written, which is the only
	// place a header of statements or a piece of a port list parses, so it
	// alone gives the header (and what it includes) diagnostics.
	inPlace := false
	var start *preprocessor.Macros
	var header, inUnit bool
	for {
		ix.mu.RLock()
		start, header, inUnit = ix.unitStartLocked(uri)
		ix.mu.RUnlock()
		inPlace = header && inUnit && !scoped
		if inUnit && !scoped {
			opts.Macros, opts.RecordReferences = start, true
			if header {
				opts.Macros = start.WithoutFile(uri)
			}
		}
		if factory != nil {
			recorder = &recordingResolver{IncludeResolver: factory()}
			resolver = recorder
		}
		res = scan(uri, text, resolver, opts)
		ix.mu.RLock()
		now, _, _ := ix.unitStartLocked(uri)
		ix.mu.RUnlock()
		if !inUnit || now == start {
			break // else a propagation moved the start while this scan ran
		}
	}
	declsByURI, occs, diagsByURI := res.Decls, res.Occurrences, res.Diagnostics
	if inPlace {
		diagsByURI = nil
	}
	importsByURI, connsByURI, memberLinks := res.imports, res.connections, res.links

	// Group occurrences by name outside the lock; occurrencesFromSVParseTokens
	// already interned each name to a single string per file.
	perName := make(map[string][]occurrence)
	for _, o := range occs {
		perName[o.Name] = append(perName[o.Name], o.stored())
	}

	// A declaration name becomes a byName key and an entry in the sorted
	// name list, which outlive this version of the file while another file
	// shares the name (and a map assignment replaces a string key with the
	// one assigned). Text from svparse may be a slice of the whole source,
	// so each name is copied, or one name would keep an old version alive.
	for _, decls := range declsByURI {
		for i := range decls {
			decls[i].Name = strings.Clone(decls[i].Name)
		}
	}

	var includes []string
	if resolver != nil {
		includes = resolver.Resolved()
	}
	ix.mu.RLock()
	hook := ix.afterScan
	ix.mu.RUnlock()
	if hook != nil {
		hook(uri)
	}
	stale, included := false, false
	var onStale func()
	var onIncludes func(string)
	defer func() { // after the lock is released
		if stale && onStale != nil {
			onStale()
		}
		if included && onIncludes != nil {
			onIncludes(uri)
		}
	}()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.settings != settings || (current != nil && !current(ix.astGen)) {
		return nil, false
	}
	onStale, onIncludes = ix.onStale, ix.onIncludes
	if !scoped {
		stale = ix.leaveLocked(uri, res.macros, res.did, includes)
	}

	if res.File != nil {
		ix.asts[uri] = res.File
		ix.structure[uri] = res.Structure
		if len(res.Directives) > 0 {
			ix.directives[uri] = res.Directives
		} else {
			delete(ix.directives, uri)
		}
		if !ix.scopes[uri].Reference {
			ix.astGen++
		}
	}
	touched := make(map[string]bool, len(declsByURI)+len(diagsByURI))
	for fileURI, decls := range declsByURI {
		touched[fileURI] = true
		ix.removeDeclarationsLocked(fileURI)
		ix.files[fileURI] = newFileDecls(decls)
		for i := range decls {
			d := &decls[i]
			if _, ok := ix.byName[d.Name]; !ok {
				ix.noteNameLocked(d.Name, +1)
			}
			ix.byName[d.Name] = append(ix.byName[d.Name], declRef{uri: fileURI, idx: i})
		}
	}
	for fileURI, diags := range diagsByURI {
		touched[fileURI] = true
		ix.errByURI[fileURI] = diags
	}
	for fileURI, imps := range importsByURI {
		touched[fileURI] = true
		ix.importsByURI[fileURI] = imps
	}
	for fileURI, conns := range connsByURI {
		touched[fileURI] = true
		ix.indexConnectionsLocked(fileURI, conns)
	}
	// Retract whatever the PREVIOUS scan of uri backed and this one no
	// longer does -- a header whose `include line was just deleted, say.
	// Those URIs are touched too, so their now-stale diagnostics get
	// republished (as an empty list) rather than sitting in the editor
	// forever.
	for _, cleared := range ix.recordContributionsLocked(uri, touched) {
		touched[cleared] = true
	}

	touchedURIs = make([]string, 0, len(touched))
	for fileURI := range touched {
		touchedURIs = append(touchedURIs, fileURI)
	}

	ix.removeOccurrencesLocked(uri)
	names := make([]string, 0, len(perName))
	for name, list := range perName {
		bucket := ix.occByName[name]
		if bucket == nil {
			bucket = make(map[string][]occurrence)
			ix.occByName[name] = bucket
		}
		bucket[uri] = list
		names = append(names, name)
	}
	ix.occNamesByURI[uri] = names

	ix.recordMemberLinksLocked(uri, memberLinks)

	for fileURI := range touched {
		delete(ix.lastScan, fileURI) // written by uri's scan, not its own
	}
	last := scanInputs{text: hashText(text), settings: settings}
	if !scoped {
		last.start, last.header, last.inUnit = start, header, inUnit
	}
	if recorder != nil {
		last.includes = recorder.reads
	}
	ix.lastScan[uri] = last

	var deps []string
	if resolver != nil {
		deps = resolver.Resolved()
	}
	wasIncluded, wasMissed := ix.dependsOn[uri], ix.misses[uri]
	ix.recordDependenciesLocked(uri, deps)
	ix.recordMissesLocked(uri, last.includes)
	included = !slices.Equal(wasIncluded, ix.dependsOn[uri]) || !slices.Equal(wasMissed, ix.misses[uri])
	ix.syncNamesLocked()

	return touchedURIs, true
}

// recordDependenciesLocked replaces uri's dependency set with deps (the
// paths an IncludeResolver reported resolving during uri's most recent
// scan) -- clearing the entry entirely for a scan that resolved none.
func (ix *Index) recordDependenciesLocked(uri string, deps []string) {
	for _, prev := range ix.dependsOn[uri] {
		if backers := ix.dependedOnBy[prev]; backers != nil {
			delete(backers, uri)
			if len(backers) == 0 {
				delete(ix.dependedOnBy, prev)
			}
		}
	}
	if len(deps) == 0 {
		delete(ix.dependsOn, uri)
		return
	}
	ix.dependsOn[uri] = slices.Clone(deps)
	for _, dep := range deps {
		backers := ix.dependedOnBy[dep]
		if backers == nil {
			backers = make(map[string]bool)
			ix.dependedOnBy[dep] = backers
		}
		backers[uri] = true
	}
}

// recordContributionsLocked records that owner's latest scan backs exactly
// the URIs in produced, and retracts whatever its previous scan backed and
// this one does not. A URI left with no contributor at all has its buckets
// cleared and is returned, so the caller can republish (an empty
// diagnostic list clears the stale one in the editor).
func (ix *Index) recordContributionsLocked(owner string, produced map[string]bool) []string {
	var dropped []string
	for _, prev := range ix.contributedTo[owner] {
		if produced[prev] {
			continue
		}
		backers := ix.contributorsOf[prev]
		delete(backers, owner)
		if len(backers) > 0 {
			continue
		}
		delete(ix.contributorsOf, prev)
		// Nothing in the workspace reaches this file any more. Clearing
		// the declarations matters as much as the diagnostics: a name that
		// arrived through an `include this file no longer has must stop
		// resolving, or goto-definition keeps opening a header the build
		// no longer reads.
		ix.clearScanBucketsLocked(prev)
		dropped = append(dropped, prev)
	}

	if len(produced) == 0 {
		delete(ix.contributedTo, owner)
		return dropped
	}
	now := make([]string, 0, len(produced))
	for u := range produced {
		now = append(now, u)
		backers := ix.contributorsOf[u]
		if backers == nil {
			backers = make(map[string]bool)
			ix.contributorsOf[u] = backers
		}
		backers[owner] = true
	}
	slices.Sort(now) // stable storage order; the set semantics don't depend on it
	ix.contributedTo[owner] = now
	return dropped
}

// recordMemberLinksLocked replaces owner's contribution to the cross-
// `include membership maps with links, retracting whatever its previous
// scan contributed first. Retraction is bounded by owner's own link count
// rather than the workspace's, since memberLinksByOwner already names the
// exact keys to revisit -- this runs on every keystroke, via SetFile.
//
// Entries from *other* owners are deliberately left in place: two files
// including the same header into the same container each record the link,
// and one of them being rescanned (or losing its `include) says nothing
// about the other.
func (ix *Index) recordMemberLinksLocked(owner string, links []memberLink) {
	for _, l := range ix.memberLinksByOwner[owner] {
		key := declRef{uri: l.ContainerURI, idx: l.ContainerIdx}
		if kept := dropOwner(ix.membersOf[key], owner); len(kept) > 0 {
			ix.membersOf[key] = kept
		} else {
			delete(ix.membersOf, key)
		}
		if kept := dropOwner(ix.containerOf[l.IncludedURI], owner); len(kept) > 0 {
			ix.containerOf[l.IncludedURI] = kept
		} else {
			delete(ix.containerOf, l.IncludedURI)
		}
	}

	if len(links) == 0 {
		delete(ix.memberLinksByOwner, owner)
		return
	}
	ix.memberLinksByOwner[owner] = links
	for _, l := range links {
		key := declRef{uri: l.ContainerURI, idx: l.ContainerIdx}
		ix.membersOf[key] = append(ix.membersOf[key], ownedLink{memberLink: l, owner: owner})
		ix.containerOf[l.IncludedURI] = append(ix.containerOf[l.IncludedURI], ownedLink{memberLink: l, owner: owner})
	}
}

func dropOwner(links []ownedLink, owner string) []ownedLink {
	out := links[:0:0]
	for _, l := range links {
		if l.owner != owner {
			out = append(out, l)
		}
	}
	return out
}

// containerStillNamedLocked reports whether (uri, idx) still denotes the
// declaration a memberLink was recorded against. A container's bucket can
// be rewritten, and its indices shifted, by a different file's scan (see
// SetFile), so a link is only trusted while the name still matches --
// otherwise stale membership would attach a header's declarations to
// whatever now sits at that index.
func (ix *Index) containerStillNamedLocked(uri string, idx int, name string) bool {
	decls := ix.fileLocked(uri).decls
	return idx >= 0 && idx < len(decls) && decls[idx].Name == name
}

// Dependents returns every URI whose last scan `include d uri, directly or
// transitively (see dependsOn's doc comment for why one hop is always
// enough) -- the set that needs reindexing when uri's content changes.
func (ix *Index) Dependents(uri string) []string {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	if len(ix.dependedOnBy[uri]) == 0 {
		return nil
	}
	return sortedKeys(ix.dependedOnBy[uri])
}

// IncludesOf is Dependents' forward counterpart: the URIs uri's own last
// scan resolved an `include to (already the full transitive set -- see
// dependsOn's doc comment). Used to find files reachable only via
// `include starting from a freshly-scanned top-level file, rather than
// every URI the index holds declarations for, which can still include a
// stale entry from a file's *previous* scan until the next rebuild's
// staleness pass runs.
func (ix *Index) IncludesOf(uri string) []string {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return slices.Clone(ix.dependsOn[uri])
}

// RemoveFile drops uri's entries entirely, returning every OTHER URI whose
// entries went with it -- a header uri was the last file to `include. Like
// SetFile's return value, those need republishing so their diagnostics
// clear.
func (ix *Index) RemoveFile(uri string) []string {
	stale := false
	var onStale func()
	defer func() {
		if stale && onStale != nil {
			onStale()
		}
	}()
	ix.mu.Lock()
	defer ix.mu.Unlock()
	stale, onStale = ix.forgetMacrosLocked(uri), ix.onStale
	cleared := ix.removeLocked(uri)
	ix.syncNamesLocked()
	delete(ix.lastScan, uri)
	for _, c := range cleared {
		delete(ix.lastScan, c)
	}
	return append(cleared, uri)
}

// removeLocked drops uri's entries from every part of the index:
// declarations, occurrences, and its dependency-graph entry. Its
// cross-`include membership links go too -- but only the ones uri's own
// scan recorded (see recordMemberLinksLocked); links recorded by another
// file that happens to `include uri belong to that file, and it may well
// still exist.
func (ix *Index) removeLocked(uri string) []string {
	// Retract what uri's own scan backed elsewhere before clearing uri
	// itself, so an included header nothing else reaches goes too.
	cleared := ix.recordContributionsLocked(uri, nil)
	// uri may still be backed by another file that `include s it, but an
	// explicit removal means gone: drop its own buckets unconditionally
	// and stop counting it as its own backer.
	if backers := ix.contributorsOf[uri]; backers != nil {
		delete(backers, uri)
		if len(backers) == 0 {
			delete(ix.contributorsOf, uri)
		}
	}
	ix.clearScanBucketsLocked(uri)
	if _, ok := ix.asts[uri]; ok {
		delete(ix.asts, uri)
		delete(ix.structure, uri)
		delete(ix.directives, uri)
		ix.astGen++
	}
	ix.removeOccurrencesLocked(uri)
	ix.recordMemberLinksLocked(uri, nil)
	ix.recordDependenciesLocked(uri, nil)
	ix.recordMissesLocked(uri, nil)
	return cleared
}

// clearScanBucketsLocked drops every bucket any scan can write for uri,
// whether uri's own or one that reached it through an `include:
// declarations, diagnostics, imports and connection sites, along with
// their by-name indexes. Occurrences, member links and dependencies are
// left alone, since only uri's own scan writes those.
func (ix *Index) clearScanBucketsLocked(uri string) {
	ix.removeDeclarationsLocked(uri)
	ix.removeConnectionsLocked(uri)
	delete(ix.errByURI, uri)
	delete(ix.importsByURI, uri)
}

// removeDeclarationsLocked drops uri's declaration entries only, leaving
// its occurrences and dependency-graph entry untouched -- used when
// rewriting just the declaration bucket for a file discovered as a side
// effect of scanning a different file's `include (see scan/SetFile),
// which has no occurrences or dependency data of its own to touch here.
func (ix *Index) removeDeclarationsLocked(uri string) {
	// A file typically declares the same name only once, but prototypes
	// and their bodies (or plain duplicates) can repeat one -- visit each
	// name's global ref list once, not once per repeat. counts[name] is how
	// many of that list's entries are uri's: exactly the declarations
	// SetFile appended for it.
	decls := ix.fileLocked(uri).decls
	counts := make(map[string]int, len(decls))
	for i := range decls {
		counts[decls[i].Name]++
	}
	for name, own := range counts {
		refs := ix.byName[name]
		// SetFile appends a file's refs at the tail of each name's list, so
		// when the file being rescanned is also the one indexed last -- the
		// steady state while typing in one buffer -- all of its refs are
		// still there and come off in O(own). Names like clk and rst_n are
		// declared by thousands of modules, so filtering the whole list on
		// every keystroke cost time proportional to the workspace, under
		// the write lock. Only when some other file was indexed in between
		// is the rest of the list filtered, preserving its order either way.
		n := len(refs)
		for own > 0 && n > 0 && refs[n-1].uri == uri {
			n--
			own--
		}
		kept := refs[:n]
		if own > 0 {
			kept = refs[:0]
			for _, r := range refs[:n] {
				if r.uri != uri {
					kept = append(kept, r)
				}
			}
		}
		clear(refs[len(kept):]) // don't keep the dropped URIs alive through the backing array
		if len(kept) == 0 {
			delete(ix.byName, name)
			ix.noteNameLocked(name, -1)
		} else {
			ix.byName[name] = kept
		}
	}
	delete(ix.files, uri)
}

// fileLocked returns uri's fileDecls, or an empty one if the index holds
// no declarations for uri.
func (ix *Index) fileLocked(uri string) *fileDecls {
	if f := ix.files[uri]; f != nil {
		return f
	}
	return emptyFileDecls
}

// indexConnectionsLocked rebuilds uri's slice of connByName, retracting
// whatever its previous scan contributed first.
func (ix *Index) indexConnectionsLocked(uri string, conns []connectionSite) {
	ix.removeConnectionsLocked(uri)
	if len(conns) == 0 {
		return
	}
	byName := make(map[string][]connectionSite)
	for _, site := range conns {
		byName[site.Name] = append(byName[site.Name], site)
	}
	names := make([]string, 0, len(byName))
	for name, sites := range byName {
		names = append(names, name)
		bucket := ix.connByName[name]
		if bucket == nil {
			bucket = make(map[string][]connectionSite)
			// A copy, since the key outlives this version of uri while
			// another file connects the same name (see SetFile).
			ix.connByName[strings.Clone(name)] = bucket
		}
		bucket[uri] = sites
	}
	ix.connNamesByURI[uri] = names
}

func (ix *Index) removeConnectionsLocked(uri string) {
	for _, name := range ix.connNamesByURI[uri] {
		if bucket := ix.connByName[name]; bucket != nil {
			delete(bucket, uri)
			if len(bucket) == 0 {
				delete(ix.connByName, name)
			}
		}
	}
	delete(ix.connNamesByURI, uri)
}

func (ix *Index) removeOccurrencesLocked(uri string) {
	for _, name := range ix.occNamesByURI[uri] {
		if bucket := ix.occByName[name]; bucket != nil {
			delete(bucket, uri)
			if len(bucket) == 0 {
				delete(ix.occByName, name)
			}
		}
	}
	delete(ix.occNamesByURI, uri)
}

func (ix *Index) locationLocked(ref declRef) Location {
	d := &ix.fileLocked(ref.uri).decls[ref.idx]
	return Location{URI: ref.uri, Line: d.Line, Character: d.Character, Kind: d.Kind, Prototype: d.Prototype}
}

func (ix *Index) locationsLocked(refs []declRef) []Location {
	out := make([]Location, len(refs))
	for i, r := range refs {
		out[i] = ix.locationLocked(r)
	}
	return out
}

// Lookup returns every known location declaring name, with no scope
// awareness -- a flat, global search. FindDefinition is almost always the
// better choice for resolving a reference at a specific position; Lookup
// remains useful where any declaration site at all is the question:
// find-references uses it to drop declaration sites when the client asks
// for references without them.
func (ix *Index) Lookup(name string) ([]Location, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	refs, ok := ix.byName[name]
	if !ok {
		return nil, false
	}
	out := make([]Location, len(refs))
	for i, r := range refs {
		out[i] = ix.locationLocked(r)
	}
	return out, true
}

// FindDefinition resolves word at (uri, line, character) to its
// declaration(s). qualifier/hasQualifier come from QualifierAt -- pass
// hasQualifier=false when word wasn't preceded by "Something::".
//
// When the resolved result is entirely Prototype declarations (extern/pure
// virtual/DPI-import, no body -- see Declaration.Prototype), this also
// looks globally for a same-name, same-kind declaration that does have a
// body, and prefers that: "definition" should mean the real body when one
// is known. The prototype and its out-of-line
// "function Class::method(...); ... endfunction" body are two same-named
// entries here; they are not linked through Declaration.ClassScope, so this
// search is by name and kind.
func (ix *Index) FindDefinition(uri string, line, character int, word, qualifier string, hasQualifier bool) ([]Location, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	refs, ok := ix.resolveRefsLocked(uri, line, character, word, qualifier, hasQualifier)
	if !ok {
		return nil, false
	}
	locs := ix.locationsLocked(refs)
	if preferred, ok := ix.preferGloballyLocked(word, refs, locs, false); ok {
		return preferred, true
	}
	return locs, true
}

// FindDeclaration resolves word the same way FindDefinition does, but
// prefers a Prototype match when one exists for the resolved name/kind --
// e.g. jumping to a class's "extern function void bar();" line rather
// than its out-of-line body. When there's no prototype anywhere for that
// name/kind, it returns exactly what FindDefinition would, since for most
// SV constructs (module, typedef, in-body function/task, ...) there's no
// meaningful declaration/definition split at all.
func (ix *Index) FindDeclaration(uri string, line, character int, word, qualifier string, hasQualifier bool) ([]Location, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	refs, ok := ix.resolveRefsLocked(uri, line, character, word, qualifier, hasQualifier)
	if !ok {
		return nil, false
	}
	locs := ix.locationsLocked(refs)
	if preferred, ok := ix.preferGloballyLocked(word, refs, locs, true); ok {
		return preferred, true
	}
	return locs, true
}

// HoverInfo resolves word the same way FindDefinition/FindDeclaration do --
// qualified / scope-chain / restricted global fallback, see
// resolveRefsLocked -- but returns the first match's full Declaration
// rather than a stripped-down Location, since hover wants real detail
// (Ports, Prototype, Kind) and only needs one good answer, not every
// location. It doesn't apply FindDefinition/FindDeclaration's
// prototype-vs-body preference; for a hover tooltip either is informative
// enough.
func (ix *Index) HoverInfo(uri string, line, character int, word, qualifier string, hasQualifier bool) (Declaration, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	refs, ok := ix.resolveRefsLocked(uri, line, character, word, qualifier, hasQualifier)
	if !ok || len(refs) == 0 {
		return Declaration{}, false
	}
	ref := ix.primaryRefLocked(refs)
	return ix.fileLocked(ref.uri).decls[ref.idx], true
}

// preferGloballyLocked checks whether every location in locs already has
// Prototype == wantPrototype (nothing to do, in which case ok is false and
// the caller should just use locs as-is). Otherwise it searches globally
// for same-name declarations with the desired Prototype-ness, restricted
// to the same Kind as locs' entries (so, e.g., preferring a prototype
// never substitutes in an unrelated module of the same name).
func (ix *Index) preferGloballyLocked(word string, refs []declRef, locs []Location, wantPrototype bool) ([]Location, bool) {
	if len(locs) == 0 {
		return nil, false
	}
	wantContainer := ix.containerNameOfLocked(refs[0])
	for _, l := range locs {
		if l.Prototype == wantPrototype {
			return nil, false // already what the caller wants; nothing to substitute
		}
	}

	kind := locs[0].Kind
	var sameFile, sameContainer, anywhere []Location
	for _, r := range ix.byName[word] {
		d := &ix.fileLocked(r.uri).decls[r.idx]
		if d.Kind != kind || d.Prototype != wantPrototype {
			continue
		}
		loc := ix.locationLocked(r)
		container := ix.containerNameOfLocked(r)
		switch {
		case r.uri == locs[0].URI:
			sameFile = append(sameFile, loc)
		case container != "" && container == wantContainer:
			sameContainer = append(sameContainer, loc)
		default:
			anywhere = append(anywhere, loc)
		}
	}
	// Ranked, not merged. The filter is name + Kind + Prototype only, with
	// no scope anywhere in it, so in UVM-style code -- where hundreds of
	// classes each define build_phase, run_phase, do_copy and new -- the
	// unranked set is hundreds of locations of which at most one is right.
	// Preferring the resolved declaration's own file, then its own
	// enclosing container, keeps the common case exact; falling back to
	// the whole workspace preserves the cross-file "extern prototype here,
	// out-of-line body there" case this exists for in the first place.
	for _, tier := range [][]Location{sameFile, sameContainer, anywhere} {
		if len(tier) > 0 {
			return tier, true
		}
	}
	return nil, false
}

// containerNameOfLocked returns the name of the declaration enclosing r,
// or "" if r is at file scope.
func (ix *Index) containerNameOfLocked(r declRef) string {
	decls := ix.fileLocked(r.uri).decls
	if parent := decls[r.idx].Parent; parent != -1 {
		return decls[parent].Name
	}
	return ""
}

// isPortContainer reports whether d is a module/interface/program, the
// three kinds that carry a port and parameter list.
func isPortContainer(d *Declaration) bool {
	return d.Kind == KindModule || d.Kind == KindInterface || d.Kind == KindProgram
}

// appendUniqueRefs appends refs to out, skipping any already present.
//
// The same declaration legitimately arrives twice: "import pkg::*;" at
// file scope AND in a module header (a common belt-and-braces pattern)
// both resolve to it, and returning it twice makes an editor render two
// identical entries in its peek list. The three sibling lookups
// (includedImportRefsLocked, childRefsLocked,
// lookupInEnclosingContainersRefsLocked) already guarded against this
// individually; this is the shared form.
func appendUniqueRefs(out []declRef, refs ...declRef) []declRef {
	for _, r := range refs {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// firstDeclLocked returns the deterministically-first declaration named
// name that keep accepts -- lowest (URI, line, character), not whichever
// the scan happened to index first. Shared by every "look this name up and
// take one" accessor (Ports, Params, Typedef, structTypedefLocked), so none of
// them stops at byName's first match and answers differently depending on
// the order files were indexed in. See primaryRefLocked.
func (ix *Index) firstDeclLocked(name string, keep func(*Declaration) bool) (declRef, *Declaration, bool) {
	var matches []declRef
	for _, r := range ix.byName[name] {
		if keep(&ix.fileLocked(r.uri).decls[r.idx]) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 0 {
		return declRef{}, nil, false
	}
	ref := ix.primaryRefLocked(matches)
	return ref, &ix.fileLocked(ref.uri).decls[ref.idx], true
}

// primaryRefLocked picks the one declaration a single-answer query should
// report, deterministically: lowest (URI, line, character) rather than
// whichever happened to be indexed first.
//
// refs order comes from byName, which is append order across SetFile
// calls, and the indexing worker pool runs those in nondeterministic file
// order. So with two packages each declaring cfg_t, hover showed one
// today and the other after a restart, with no source change. Same
// ordering discipline WorkspaceSymbols already applies for the same
// reason -- see its topK comparator.
func (ix *Index) primaryRefLocked(refs []declRef) declRef {
	best := refs[0]
	bestDecl := &ix.fileLocked(best.uri).decls[best.idx]
	for _, r := range refs[1:] {
		d := &ix.fileLocked(r.uri).decls[r.idx]
		switch {
		case r.uri != best.uri:
			if r.uri > best.uri {
				continue
			}
		case d.Line != bestDecl.Line:
			if d.Line > bestDecl.Line {
				continue
			}
		case d.Character >= bestDecl.Character:
			continue
		}
		best, bestDecl = r, d
	}
	return best
}

// resolveRefsLocked is the shared scope-aware resolution used by
// FindDefinition, FindDeclaration, and HoverInfo:
//  1. A qualified reference ("Pkg::name" or "Class::name") is resolved by
//     first finding the qualifier (searched globally among class/package
//     declarations), then searching only its direct children.
//  2. A click directly on a declaration's own name always resolves to
//     that declaration -- the trivial case, but not one the scope-chain
//     walk below covers on its own for a declaration with no enclosing
//     container (e.g. a lone file-scope typedef in a header with nothing
//     else in it: innermostContaining only ever finds a *container*
//     kind, so the walk never even starts).
//  3. Otherwise, an unqualified reference is resolved by walking outward
//     from the declaration enclosing the click position in the current
//     file (function -> class -> package, etc.), preferring the
//     innermost match -- the same shadowing order the SV LRM specifies --
//     and finally that file's own file scope.
//  4. If nothing in that chain matches, and uri's content was itself
//     `include d into some container's body, that container's scope is
//     searched (see lookupInEnclosingContainersRefsLocked): a declaration
//     written in a header pulled into a package body is lexically inside
//     that package, so the package's other members are in scope for it.
//     It comes before the import and `include steps below for the same
//     reason step 3 does -- it's the rest of this reference's own
//     enclosing scope, not a name some other file made visible.
//  5. Then every package this scope can see via an "import pkg::*;"/
//     "import pkg::name;" statement (see importsByURI,
//     lookupInImportsRefsLocked) is searched -- those written in this
//     file first, then those it picked up from an `include d header. An
//     import is a first-class SV scoping construct with real lexical
//     nesting, so it's checked before `include -- it composes with the
//     same container-ancestor chain step 3 already walks, rather than the
//     unscoped, file-wide visibility `include grants regardless of where
//     the `include line itself sits.
//  6. Still nothing? uri's own `include d files (see dependsOn) are
//     searched next, unrestricted by Kind -- unlike the global fallback
//     below, an `include is an explicit dependency the file itself
//     declared, so a typedef/parameter/anything else visible through it is
//     legitimately in scope, not a guess. This is what makes a type
//     declared in a shared header resolve from every file that includes
//     it.
//  7. Only then does it fall back to a global search restricted to
//     module/interface/program/class/package names, since those are the
//     kinds realistically referenceable by bare name from anywhere in the
//     workspace regardless of any `include; a bare cross-file function/
//     task/typedef match outside of 4/5 would usually be wrong without a
//     real elaborator to confirm reachability.
func (ix *Index) resolveRefsLocked(uri string, line, character int, word, qualifier string, hasQualifier bool) ([]declRef, bool) {
	refs, ok := ix.resolveAnyRefsLocked(uri, line, character, word, qualifier, hasQualifier)
	if !ok || len(ix.scopes) == 0 {
		return refs, ok
	}
	// A reference file only fills gaps: where the design declares the name
	// too, its declaration is the answer.
	if design := slices.DeleteFunc(slices.Clone(refs), func(r declRef) bool { return ix.scopes[r.uri].Reference }); len(design) > 0 {
		return design, true
	}
	return refs, true
}

// resolveAnyRefsLocked is resolveRefsLocked before reference files are
// ranked behind the design's own declarations.
func (ix *Index) resolveAnyRefsLocked(uri string, line, character int, word, qualifier string, hasQualifier bool) ([]declRef, bool) {
	if hasQualifier {
		return ix.lookupQualifiedRefsLocked(qualifier, word)
	}

	if refs, ok := ix.lookupSelfRefLocked(uri, line, character, word); ok {
		return refs, true
	}

	refs, later := ix.lookupInScopeRefsLocked(uri, line, character, word)
	if len(refs) != 0 {
		return refs, true
	}

	if refs, ok := ix.lookupInEnclosingContainersRefsLocked(uri, word); ok {
		return refs, true
	}

	refs, laterImports := ix.lookupInImportsRefsLocked(uri, line, character, word)
	if len(refs) != 0 {
		return refs, true
	}

	if refs, ok := ix.lookupInIncludesRefsLocked(uri, word); ok {
		return refs, true
	}

	// Like svparse's LookupAt, keep a later type as a navigation target
	// when no visible declaration supplies the name.
	if len(later) != 0 {
		return later, true
	}
	if len(laterImports) != 0 {
		return laterImports, true
	}

	var out []declRef
	for _, r := range ix.byName[word] {
		d := &ix.fileLocked(r.uri).decls[r.idx]
		if IsGloballyReferenceable(d.Kind) {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// importVisibleAtLocked reports whether imp is visible from (line,
// character) in uri: a file-scope import (Parent == -1) is visible
// everywhere in the file -- approximating SV's real compilation-unit
// ($unit) import scoping, since this index has no cross-file compilation-
// unit model (see Index's doc comment on what "scope-aware" means). A container-scoped import (a header or body import
// inside a module/interface/program/class/package) is visible within that
// container and its descendants only -- checked by walking (line,
// character)'s own container-ancestor chain, the same chain
// lookupInScopeRefsLocked walks for ordinary shadowing, and testing
// whether imp.Parent appears on it. The caller checks the order of
// type imports against the use.
func (ix *Index) importVisibleAtLocked(imp importDecl, ancestors map[int]bool) bool {
	return imp.Parent == -1 || ancestors[imp.Parent]
}

// ancestorScopesLocked returns every container index enclosing (line,
// character) in uri.
//
// Computed once per request rather than per import: the container search
// and the chain walk are the same for every import statement in the file,
// and redoing both for each one in importVisibleAtLocked would make a
// UVM-style file with 30 imports do that work 30 times over for one
// identical answer.
func (ix *Index) ancestorScopesLocked(uri string, line, character int) map[int]bool {
	f := ix.fileLocked(uri)
	out := make(map[int]bool)
	for idx := f.innermostContaining(line, character); idx != -1; idx = f.decls[idx].Parent {
		out[idx] = true
	}
	return out
}

// lookupInImportsRefsLocked resolves word via every import visible at
// (uri, line, character) -- see importVisibleAtLocked for which those
// are, and importMemberRefsLocked for what one of them grants.
//
// Failing that, the imports uri picked up from the files it `include s
// are tried (see includedImportRefsLocked). They rank second because an
// import written in this file is the more specific statement of intent,
// and because an included one is only visible file-wide by
// approximation.
//
// Multiple visible imports whose package happens to declare the same word
// (e.g. two wildcard-imported packages both defining "foo") are
// deliberately NOT disambiguated -- every match is returned, the same
// "return every plausible candidate" behavior lookupQualifiedRefsLocked
// already has when a qualifier name is ambiguous across files. Picking
// one silently could easily be wrong; this index has no elaborator to
// confirm which one a real compile would actually bind.
func (ix *Index) lookupInImportsRefsLocked(uri string, line, character int, word string) (out, later []declRef) {
	ancestors := ix.ancestorScopesLocked(uri, line, character)
	for _, imp := range ix.importsByURI[uri] {
		if !ix.importVisibleAtLocked(imp, ancestors) {
			continue
		}
		for _, ref := range ix.importMemberRefsLocked(imp, word) {
			if before(line, character, imp.Line, imp.Character) && ix.fileLocked(ref.uri).decls[ref.idx].declaresType() {
				later = appendUniqueRefs(later, ref)
			} else {
				out = appendUniqueRefs(out, ref)
			}
		}
	}
	if len(out) == 0 {
		out = ix.includedImportRefsLocked(uri, word)
	}
	return out, later
}

// importMemberRefsLocked resolves word through one import statement: a
// specific ("import pkg::name;") import only grants visibility to that
// one name, a wildcard ("import pkg::*;") to anything the package
// declares. Restricted to Kind == KindPackage (SV import syntax, LRM
// 26.3, is package-only, unlike a qualified Pkg::name/Class::name
// reference which also allows a class) -- defensive against a workspace
// where the imported identifier isn't actually a package, matching
// lookupQualifiedRefsLocked's own Kind check. Deciding *whether* an
// import applies at all is the caller's job; the three callers each scope
// it differently (a position, a container, an `include).
func (ix *Index) importMemberRefsLocked(imp importDecl, word string) []declRef {
	if imp.Member != "*" && imp.Member != word {
		return nil
	}
	var out []declRef
	for _, qref := range ix.byName[imp.Package] {
		if ix.fileLocked(qref.uri).decls[qref.idx].Kind != KindPackage {
			continue
		}
		out = append(out, ix.childRefsLocked(qref.uri, qref.idx, word)...)
	}
	return out
}

// includedImportRefsLocked resolves word through the imports ownerURI
// picked up from the files it `include s (direct or transitive --
// dependsOn already holds the full set). After preprocessing an included
// import is just an import statement sitting in the includer, so a shared
// "project imports" header pulled into many modules grants them all the
// visibility it names.
//
// Only the included file's *file-scope* imports carry over. One nested in
// a container declared inside the header itself ("module m; import
// p::*; endmodule" in a .svh) stays that container's, and references
// inside it are in the header's own file, where the ordinary lookup
// already finds it.
//
// The result is visible file-wide in ownerURI rather than scoped to
// wherever the `include line sits: the index doesn't record include-site
// positions at all, and this matches the unscoped visibility an `include
// already grants for declarations reached through it (see
// resolveRefsLocked step 6).
func (ix *Index) includedImportRefsLocked(ownerURI, word string) []declRef {
	deps := ix.dependsOn[ownerURI]
	if len(deps) == 0 {
		return nil
	}
	var out []declRef
	for _, dep := range deps {
		for _, imp := range ix.importsByURI[dep] {
			if imp.Parent != -1 {
				continue
			}
			// Two headers importing the same package resolve to one place.
			for _, ref := range ix.importMemberRefsLocked(imp, word) {
				if !slices.Contains(out, ref) {
					out = append(out, ref)
				}
			}
		}
	}
	return out
}

// lookupInIncludesRefsLocked searches uri's own `include d files (direct
// or transitive -- dependsOn already holds the full set, see its doc
// comment) for word, unrestricted by Kind.
func (ix *Index) lookupInIncludesRefsLocked(uri, word string) ([]declRef, bool) {
	deps := ix.dependsOn[uri]
	if len(deps) == 0 {
		return nil, false
	}
	depSet := make(map[string]bool, len(deps))
	for _, d := range deps {
		depSet[d] = true
	}
	var out []declRef
	for _, r := range ix.byName[word] {
		// File scope only. An `include makes the header's top-level
		// content visible to the includer, but a name declared inside a
		// module/class/package in that header is not in scope unqualified
		// -- resolving it here is a WRONG answer that masks a real compile
		// error, and hover and rename then propagate it. Same rule
		// childRefsLocked applies to the membership direction.
		if depSet[r.uri] && ix.fileLocked(r.uri).decls[r.idx].Parent == -1 {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// Ports returns the port list of a module/interface/program declaration
// named name, if one exists in the index (the first match wins if there
// happen to be duplicates, which would itself indicate a build problem
// elsewhere). Used for named-port-connection completion at an
// instantiation site.
func (ix *Index) Ports(name string) ([]Port, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	_, d, ok := ix.firstDeclLocked(name, isPortContainer)
	if !ok {
		return nil, false
	}
	return d.Ports(), true
}

// Params returns the overridable ("parameter", not "localparam") entries
// of a module/interface/program declaration's own "#( ... )" parameter
// port list, if one exists in the index. Used for parameter-override
// completion at an instantiation site, the "#(...)" counterpart to
// Ports/named-port-connection completion.
func (ix *Index) Params(name string) ([]Port, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	_, d, ok := ix.firstDeclLocked(name, isPortContainer)
	if !ok {
		return nil, false
	}
	return d.Params(), true
}

// StructFieldLocation returns where field is declared inside the struct or
// union typedef named typeName.
//
// A field has no Declaration of its own (it lives on the typedef, as
// Declaration.Fields), so this is the only way to point at one -- what
// goto-definition on "receiver.field" needs, alongside the receiver-type
// resolution hover and completion already do. Port.Line/Character are
// populated for typedef fields specifically; see structUnionFields.
func (ix *Index) StructFieldLocation(typeName, field string) (Location, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	ref, fields, ok := ix.structTypedefLocked(typeName)
	if !ok {
		return Location{}, false
	}
	for _, f := range fields {
		if f.Name == field {
			return Location{URI: ref.uri, Line: f.Line, Character: f.Character}, true
		}
	}
	return Location{}, false
}

// StructFields returns the field list of a struct or union typedef named
// typeName, if one exists in the index (the first match wins if there
// happen to be duplicates, the same simplification Ports/Params already
// make). Used for struct-member completion after "receiver." once the
// receiver's own declared type name has been resolved (see Declaration.
// TypeName) -- typeName not matching anything at all (a builtin keyword,
// or a non-struct/union typedef) isn't a special case here, just an
// ordinary "not found".
func (ix *Index) StructFields(typeName string) ([]Port, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	_, fields, ok := ix.structTypedefLocked(typeName)
	return fields, ok
}

// structTypedefLocked is StructFields' body, additionally handing back a
// reference to the typedef declaration itself.
// ScopedOccurrencesForStructField needs the typedef's own source span,
// because a field has no Declaration of its own whose position it could
// look up instead (see Declaration.Fields, which reuses Port's
// name-and-detail shape and carries no position).
func (ix *Index) structTypedefLocked(typeName string) (declRef, []Port, bool) {
	ref, d, ok := ix.firstDeclLocked(typeName, func(d *Declaration) bool {
		return d.Kind == KindTypedef && (d.TypedefKind() == TypedefStruct || d.TypedefKind() == TypedefUnion)
	})
	if !ok {
		return declRef{}, nil, false
	}
	return ref, d.Fields(), true
}

// ScopedOccurrencesForStructField returns every occurrence of field that is
// itself a "<x>.field" access whose receiver has the same struct/union type
// receiver has at (uri, line, character), plus field's own declaration site
// inside that typedef's body. ok is false when the query isn't a struct-field
// access after all -- receiver doesn't resolve, isn't struct/union-typed, or
// that struct has no field by this name -- and the caller then falls back to
// plain ScopedOccurrences, exactly as structFieldHover falls back to HoverInfo.
//
// It exists because struct/union members are not indexed as Declarations of
// their own: they live only on the typedef, as Declaration.Fields. A bare
// field name therefore resolves to nothing, and ScopedOccurrences hands back
// its unscoped, name-wide fallback -- every identically-spelled identifier in
// the workspace, unrelated modules' ports and signals included. That fallback
// is right for a genuinely unresolvable name and wrong here, where the
// information needed to resolve the query (the receiver's type) is sitting in
// the query itself.
//
// Occurrence.Receiver is what makes the result-side filter affordable: only
// occurrences that are a field access at all get resolved, so a common field
// name's thousands of bare-identifier occurrences are rejected on a string
// comparison rather than a scope-chain walk each.
//
// Candidate receivers are resolved unqualified -- the token stream records
// the identifier before the dot and not any "pkg::" ahead of it -- so an
// access written "pkg::st.field" simply won't match and drops out. Receiver
// types are compared by bare TypeName, matching what StructFields itself
// does, so two same-named struct typedefs in different packages still merge:
// a pre-existing limitation shared with hover and completion, not one
// introduced here.
func (ix *Index) ScopedOccurrencesForStructField(uri string, line, character int, receiver, qualifier string, hasQualifier bool, field string) ([]Location, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	typeName, ok := ix.receiverTypeNameLocked(uri, line, character, receiver, qualifier, hasQualifier)
	if !ok {
		return nil, false
	}
	typedef, fields, ok := ix.structTypedefLocked(typeName)
	if !ok {
		return nil, false
	}
	i := slices.IndexFunc(fields, func(f Port) bool { return f.Name == field })
	if i < 0 {
		return nil, false
	}
	decl := fields[i]

	bucket := ix.occByName[field]
	uris := sortedKeys(bucket)

	// One file accesses the same receiver over and over ("txn.addr" 300
	// times), and each resolution walks that file's whole declaration
	// bucket. The scope the occurrence sits in is what decides the answer,
	// so memoizing on (file, receiver, enclosing scope) collapses those 300
	// walks to one or two.
	type receiverKey struct {
		uri      string
		receiver string
		scope    int
	}
	memo := make(map[receiverKey]string)

	var out []Location
	for _, u := range uris {
		f := ix.fileLocked(u)
		for _, occ := range bucket[u] {
			var keep bool
			switch {
			case occ.receiver() != "":
				key := receiverKey{u, occ.receiver(), f.innermostContaining(int(occ.line), int(occ.character))}
				t, seen := memo[key]
				if !seen {
					t, _ = ix.receiverTypeNameLocked(u, int(occ.line), int(occ.character), occ.receiver(), "", false)
					memo[key] = t
				}
				keep = t != "" && t == typeName
			case u == typedef.uri:
				// The field's own declaration inside the typedef body, which
				// has no receiver to match on. Matched by the position
				// Port.Line/Character recorded for it, the only one a field
				// has -- a struct body pulled in across an `include boundary
				// therefore won't match here, the same cross-file gap
				// Declaration.Fields has generally.
				keep = int(occ.line) == decl.Line && int(occ.character) == decl.Character
			}
			if keep {
				out = append(out, Location{URI: u, Line: int(occ.line), Character: int(occ.character)})
			}
		}
	}
	return out, true
}

// receiverTypeNameLocked resolves receiver at (uri, line, character) and
// reports its declared type's bare name -- the same Declaration.TypeName
// struct-member completion and hover already key off.
func (ix *Index) receiverTypeNameLocked(uri string, line, character int, receiver, qualifier string, hasQualifier bool) (string, bool) {
	refs, ok := ix.resolveRefsLocked(uri, line, character, receiver, qualifier, hasQualifier)
	if !ok || len(refs) == 0 {
		return "", false
	}
	ref := ix.primaryRefLocked(refs)
	if d := ix.fileLocked(ref.uri).decls[ref.idx]; d.TypeName != "" {
		return d.TypeName, true
	}
	return "", false
}

// Typedef returns the full Declaration of a typedef named name, if one
// exists in the index (first match wins, the same simplification Ports/
// Params/StructFields already make). Unlike StructFields, this isn't
// filtered to struct/union -- it's used by hover to render a variable's
// or port's declared type as a full expansion (e.g. showing a struct's
// member list, the same way hovering the typedef itself does) whenever
// that type turns out to be a typedef, whatever kind it is.
func (ix *Index) Typedef(name string) (Declaration, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	_, d, ok := ix.firstDeclLocked(name, func(d *Declaration) bool { return d.Kind == KindTypedef })
	if !ok {
		return Declaration{}, false
	}
	return *d, true
}

// OccurrencesInFile is ScopedOccurrences restricted to one file, for
// document highlight -- a within-document visual aid that discards
// everything outside the current file anyway.
//
// Doing that filtering here rather than in the caller is the point: the
// unscoped fallback flattens every occurrence of the name in the whole
// workspace into a slice first, and the caller then throws away all but
// one file's worth. On a common signal name in a large workspace that is
// a five-figure allocation per cursor move.
func (ix *Index) OccurrencesInFile(uri string, line, character int, word, qualifier string, hasQualifier bool) []Location {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	if IsKeyword(word) {
		return nil
	}

	refs, ok := ix.resolveRefsLocked(uri, line, character, word, qualifier, hasQualifier)
	if !ok || len(refs) == 0 {
		return ix.occurrencesInFileLocked(word, uri)
	}

	ref := ix.primaryRefLocked(refs)
	d := &ix.fileLocked(ref.uri).decls[ref.idx]
	container, restrict := ix.containerScopeLocked(ref.uri, d)
	if !restrict {
		if ix.filtersUnrelatedLocked(ref, d) {
			return ix.filteredOccurrencesLocked(word, refs, ref, uri, line, character, uri)
		}
		return ix.occurrencesInFileLocked(word, uri)
	}
	if ref.uri != uri {
		// The declaration's scope is a container in another file, so no
		// occurrence in this one can be inside it. Connection sites still
		// can be, though.
		return append(ix.connectionOccurrencesInFileLocked(ref.uri, d, word, uri), ix.namedArgOccurrencesInFileLocked(ref.uri, d, container, word, uri)...)
	}

	var out []Location
	locals := ix.subprogramLocalsLocked(container, uri, word)
	for _, occ := range ix.occByName[word][uri] {
		if !posWithinBounds(int(occ.line), int(occ.character), container.Line, container.Character, container.EndLine, container.EndCharacter) {
			continue
		}
		if locals.hide(occ) {
			continue
		}
		out = append(out, Location{URI: uri, Line: int(occ.line), Character: int(occ.character)})
	}
	out = append(out, ix.connectionOccurrencesInFileLocked(ref.uri, d, word, uri)...)
	return append(out, ix.namedArgOccurrencesInFileLocked(ref.uri, d, container, word, uri)...)
}

// subprogramLocals are the locals and arguments of one name declared in the
// functions and tasks of a file, for the container-wide searches below. Inside
// a subprogram a use of the name denotes the local (the innermost scope wins,
// LRM 23.9), not the container's member, once the local is declared. A use
// before the declaration is kept: it is not provably the local.
type subprogramLocals []struct{ decl, sub *Declaration }

// subprogramLocalsLocked lists the locals of name in uri when the search is
// over a container that is not itself a subprogram.
func (ix *Index) subprogramLocalsLocked(container *Declaration, uri, name string) subprogramLocals {
	if container.Kind == KindFunction || container.Kind == KindTask {
		return nil
	}
	var out subprogramLocals
	decls := ix.fileLocked(uri).decls
	for _, r := range ix.byName[name] {
		if r.uri != uri {
			continue
		}
		d := &decls[r.idx]
		switch d.Kind {
		case KindVariable, KindParameter, KindArgument, KindTypedef:
		default:
			continue
		}
		if d.Parent < 0 {
			continue
		}
		if sub := &decls[d.Parent]; sub.Kind == KindFunction || sub.Kind == KindTask {
			out = append(out, struct{ decl, sub *Declaration }{d, sub})
		}
	}
	return out
}

func (l subprogramLocals) hide(occ occurrence) bool {
	for _, e := range l {
		if posWithinBounds(int(occ.line), int(occ.character), e.sub.Line, e.sub.Character, e.sub.EndLine, e.sub.EndCharacter) &&
			(int(occ.line) > e.decl.Line || int(occ.line) == e.decl.Line && int(occ.character) >= e.decl.Character) {
			return true
		}
	}
	return false
}

func (ix *Index) namedArgOccurrencesInFileLocked(subURI string, d, sub *Declaration, word, uri string) []Location {
	if d.Kind != KindArgument {
		return nil
	}
	return ix.namedArgOccurrencesLocked(subURI, sub, word, uri)
}

func (ix *Index) connectionOccurrencesInFileLocked(containerURI string, d *Declaration, word, uri string) []Location {
	if d.Kind != KindPort && d.Kind != KindParameter {
		return nil
	}
	var out []Location
	for _, loc := range ix.connectionOccurrencesLocked(containerURI, d.Parent, word, d.Kind) {
		if loc.URI == uri {
			out = append(out, loc)
		}
	}
	return out
}

// occurrencesInFileLocked is occurrencesLocked for a single URI.
func (ix *Index) occurrencesInFileLocked(name, uri string) []Location {
	occs := ix.occByName[name][uri]
	out := make([]Location, 0, len(occs))
	for _, occ := range occs {
		out = append(out, Location{URI: uri, Line: int(occ.line), Character: int(occ.character)})
	}
	return out
}

func (ix *Index) occurrencesLocked(name string) []Location {
	bucket := ix.occByName[name]

	// Map iteration order is nondeterministic; sort the URIs so results
	// are stable across calls (occurrences within one file are already in
	// token order).
	uris := make([]string, 0, len(bucket))
	total := 0
	for uri, occs := range bucket {
		uris = append(uris, uri)
		total += len(occs)
	}
	slices.Sort(uris)

	out := make([]Location, 0, total)
	for _, uri := range uris {
		for _, occ := range bucket[uri] {
			out = append(out, Location{URI: uri, Line: int(occ.line), Character: int(occ.character)})
		}
	}
	return out
}

// ScopedOccurrences resolves word at (uri, line, character) the same way
// FindDefinition does, then returns every occurrence of it that's
// realistically relevant to that specific declaration rather than every
// occurrence of the same text anywhere in the workspace:
//
//   - If word doesn't resolve to a known declaration at all, there's
//     nothing to restrict by -- return every occurrence of the raw text.
//   - If it resolves to a module/interface/program/class/package (see
//     IsGloballyReferenceable), those are meant to be referenced from
//     anywhere, so the search stays workspace-wide.
//   - If it resolves to a function/task/typedef/enum member declared
//     directly inside a module/interface/program, the search is
//     restricted to that container's span in that one file: SV gives
//     module-internal declarations no qualified-external-access
//     mechanism, so this is a safe restriction, not just an
//     optimization -- a same-named helper in a different module cannot
//     be the same symbol.
//   - If it resolves to a port or parameter declared directly inside a
//     module/interface/program, the search is likewise restricted to that
//     container's span, UNION every named connection site anywhere in the
//     workspace that targets this specific (module, name) pair -- the
//     declaration-side mirror of
//     ScopedOccurrencesForInstantiationConnection, so starting a
//     rename/references query from the port/parameter's own declaration
//     finds the same instantiation sites that starting from one of those
//     connection sites already would. Without this, renaming a port from
//     its declaration silently leaves every named connection to it (e.g.
//     ".portName(" at another module's instantiation) stale.
//   - If it resolves to a function/task argument, the search is
//     restricted to that subprogram's span, UNION every "(.name(" site
//     elsewhere that isn't a port connection, since a call may name the
//     argument (see namedArgOccurrencesLocked).
//   - If it resolves to a function/task local, the search is restricted to
//     that subprogram's span (LRM 13.3, 23.9).
//   - If it resolves to a package member, a class member or a file-scope
//     declaration, the search stays workspace-wide (each can be
//     referenced from another file: pkg::name or an import, Class::name,
//     a handle, an inherited bare name, `include or $unit) but
//     occurrences that provably cannot denote it are dropped (see
//     filteredOccurrencesLocked): a blacklist, so anything ambiguous
//     is kept.
//   - Otherwise the search stays workspace-wide.
func (ix *Index) ScopedOccurrences(uri string, line, character int, word, qualifier string, hasQualifier bool) []Location {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	refs, ok := ix.resolveRefsLocked(uri, line, character, word, qualifier, hasQualifier)
	if !ok || len(refs) == 0 {
		return ix.occurrencesLocked(word)
	}

	ref := ix.primaryRefLocked(refs)
	d := &ix.fileLocked(ref.uri).decls[ref.idx]
	container, restrict := ix.containerScopeLocked(ref.uri, d)
	if !restrict {
		if ix.filtersUnrelatedLocked(ref, d) {
			return ix.filteredOccurrencesLocked(word, refs, ref, uri, line, character, "")
		}
		return ix.occurrencesLocked(word)
	}

	var out []Location
	conn := ix.connectionPositionsLocked(word, ref.uri)
	locals := ix.subprogramLocalsLocked(container, ref.uri, word)
	for _, occ := range ix.occByName[word][ref.uri] {
		if !posWithinBounds(int(occ.line), int(occ.character), container.Line, container.Character, container.EndLine, container.EndCharacter) {
			continue
		}
		// A ".name(" connection token names the instantiated module's
		// port/parameter, not this declaration; connectionOccurrencesLocked
		// re-adds the ones that really target it.
		if conn[[2]int{int(occ.line), int(occ.character)}] {
			continue
		}
		if locals.hide(occ) {
			continue
		}
		out = append(out, Location{URI: ref.uri, Line: int(occ.line), Character: int(occ.character)})
	}
	if d.Kind == KindPort || d.Kind == KindParameter {
		out = append(out, ix.connectionOccurrencesLocked(ref.uri, d.Parent, word, d.Kind)...)
	}
	if d.Kind == KindArgument {
		out = append(out, ix.namedArgOccurrencesLocked(ref.uri, container, word, "")...)
	}
	return dedupLocations(out)
}

// dedupLocations drops repeated {URI, Line, Character} entries, keeping the
// first occurrence and the original order.
func dedupLocations(locs []Location) []Location {
	if len(locs) < 2 {
		return locs
	}
	type key struct {
		uri        string
		line, char int
	}
	seen := make(map[key]bool, len(locs))
	out := locs[:0]
	for _, l := range locs {
		k := key{l.URI, l.Line, l.Character}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, l)
	}
	return out
}

// namedArgOccurrencesLocked returns every "(.name(" / ", .name(" site
// outside the subprogram sub (declared in subURI) that isn't a named port
// connection: any of them may be a named argument in a call to sub. The
// callee isn't resolved, so this over-approximates on purpose; dropping a
// real call site would leave rename half done. Only uri is searched when
// onlyURI is non-empty.
func (ix *Index) namedArgOccurrencesLocked(subURI string, sub *Declaration, name, onlyURI string) []Location {
	bucket := ix.occByName[name]
	uris := urisIn(bucket, onlyURI)

	var out []Location
	for _, u := range uris {
		conn := ix.connectionPositionsLocked(name, u)
		for _, occ := range bucket[u] {
			if !occ.namedArg() || conn[[2]int{int(occ.line), int(occ.character)}] {
				continue
			}
			if u == subURI && posWithinBounds(int(occ.line), int(occ.character), sub.Line, sub.Character, sub.EndLine, sub.EndCharacter) {
				continue // already in the span result
			}
			out = append(out, Location{URI: u, Line: int(occ.line), Character: int(occ.character)})
		}
	}
	return out
}

// filtersUnrelatedLocked reports whether references to d (the declaration
// ref points at) go through filteredOccurrencesLocked: a non-container
// declaration that is a package member or sits at file scope. Both can be
// referenced from any file, so they can't be span-restricted, but both
// obey the same drop rules.
func (ix *Index) filtersUnrelatedLocked(ref declRef, d *Declaration) bool {
	if IsGloballyReferenceable(d.Kind) {
		return false
	}
	if d.Parent == -1 {
		return true
	}
	k := ix.fileLocked(ref.uri).decls[d.Parent].Kind
	return k == KindPackage || k == KindClass
}

// filteredOccurrencesLocked returns the workspace-wide occurrences of
// name minus those the language proves are not references to the package
// member or file-scope declaration refs resolved to (see
// filtersUnrelatedLocked). Only uri (when onlyURI is non-empty) is
// searched, for document highlight.
//
// It is a blacklist on purpose: this index has no elaborator, so
// re-resolving every candidate and keeping only matches could miss real
// references, which is worse than a false one (especially for rename).
// An occurrence is dropped only when:
//
//  1. it is a named connection site (".name("), which names the
//     instantiated module's port/parameter, never a package member or
//     file-scope name;
//  2. it is a member select ("a.name");
//  3. it is written "q::name" and q::name resolves, but not to the target
//     (so q is another package, and any export of the target's package
//     through q would make q::name resolve to the target and be kept).
//     A file-scope declaration in a header `include d into a package body
//     resolves as that package's member, so "pkg::name" is kept for it;
//     "$unit::name" resolves to nothing and is kept;
//  4. it is bare and shadowed by a local declaration (see
//     occurrenceFilter.shadowed).
//
// The query position and the declaration site are always kept.
func (ix *Index) filteredOccurrencesLocked(name string, refs []declRef, primary declRef, qURI string, qLine, qChar int, onlyURI string) []Location {
	f := ix.newOccurrenceFilterLocked(name, refs, primary, qURI, qLine, qChar)

	bucket := ix.occByName[name]
	uris := urisIn(bucket, onlyURI)

	var out []Location
	for _, u := range uris {
		conn := ix.connectionPositionsLocked(name, u)
		for _, occ := range bucket[u] {
			if f.keep(u, occ, conn) {
				out = append(out, Location{URI: u, Line: int(occ.line), Character: int(occ.character)})
			}
		}
	}
	return out
}

// connectionPositionsLocked returns the positions of every named
// connection site called name in uri, or nil when there are none.
func (ix *Index) connectionPositionsLocked(name, uri string) map[[2]int]bool {
	sites := ix.connByName[name][uri]
	if len(sites) == 0 {
		return nil
	}
	out := make(map[[2]int]bool, len(sites))
	for _, s := range sites {
		out[[2]int{s.Line, s.Character}] = true
	}
	return out
}

// occurrenceFilter holds the per-query state filteredOccurrencesLocked
// applies its drop rules with.
type occurrenceFilter struct {
	ix      *Index
	name    string
	targets map[declRef]bool
	// localDecls[uri] lists the indices (into ix.fileLocked(uri).decls) of every
	// declaration named name whose parent is a container: the only
	// declarations that can shadow the target. Most files have none.
	localDecls map[string][]int
	// qualMemo[q] caches qualifiedElsewhere(q).
	qualMemo map[string]bool

	// class is the target's class when it is a class member ("" otherwise),
	// with the member's kind: a class member is reached by more routes than a
	// package member, so several rules differ (see keep and shadowed).
	class       string
	classMember Kind

	qURI          string
	qLine, qChar  int
	declURI       string
	declLine      int
	declCharacter int
}

func (ix *Index) newOccurrenceFilterLocked(name string, refs []declRef, primary declRef, qURI string, qLine, qChar int) *occurrenceFilter {
	d := &ix.fileLocked(primary.uri).decls[primary.idx]
	f := &occurrenceFilter{
		ix:            ix,
		name:          name,
		targets:       make(map[declRef]bool, len(refs)),
		localDecls:    make(map[string][]int),
		qualMemo:      make(map[string]bool),
		qURI:          qURI,
		qLine:         qLine,
		qChar:         qChar,
		declURI:       primary.uri,
		declLine:      d.Line,
		declCharacter: d.Character,
	}
	if d.Parent != -1 {
		if p := &ix.fileLocked(primary.uri).decls[d.Parent]; p.Kind == KindClass {
			f.class, f.classMember = p.Name, d.Kind
		}
	}
	for _, r := range refs {
		f.targets[r] = true
	}
	for _, r := range ix.byName[name] {
		decls := ix.fileLocked(r.uri).decls
		if p := decls[r.idx].Parent; p != -1 && isContainerKind(decls[p].Kind) {
			f.localDecls[r.uri] = append(f.localDecls[r.uri], r.idx)
		}
	}
	return f
}

// keep applies the drop rules to one occurrence in uri; conn is uri's
// connectionPositionsLocked.
func (f *occurrenceFilter) keep(uri string, occ occurrence, conn map[[2]int]bool) bool {
	if f.isAnchor(uri, occ) {
		return true
	}
	// A named connection site names the port or parameter of the instantiated
	// module (LRM 23.3.2), never a class member. A parameterized class's
	// "C#(.P(1))" does name a class parameter (LRM 8.25), so it stays when the
	// target is one.
	if conn[[2]int{int(occ.line), int(occ.character)}] && !(f.class != "" && f.classMember == KindParameter) {
		return false
	}
	if f.class != "" {
		return f.keepClassMember(uri, occ)
	}
	if occ.receiver() != "" {
		return false
	}
	if occ.qualifier() != "" {
		return !f.qualifiedElsewhere(occ.qualifier())
	}
	return !f.shadowed(uri, occ)
}

// keepClassMember is keep for a class member target (LRM 8.5). A member
// select is kept: "h.x" and "this.x" (LRM 8.11) reach it through an object
// whose class is not known here. A scope-resolved use is dropped only when
// the scope is the compilation unit or a package, which hold no class members
// (LRM 8.23, 26.4): "C::x", "Derived::x" and "super::x" stay. A bare use is
// dropped only when a local declaration provably hides the member (see
// shadowed).
func (f *occurrenceFilter) keepClassMember(uri string, occ occurrence) bool {
	if occ.receiver() != "" {
		return true
	}
	if q := occ.qualifier(); q != "" {
		return !f.packageOnly(q)
	}
	return !f.shadowed(uri, occ)
}

// packageOnly reports whether q names the compilation unit or only packages.
func (f *occurrenceFilter) packageOnly(q string) bool {
	if q == "$unit" {
		return true
	}
	refs := f.ix.byName[q]
	if len(refs) == 0 {
		return false
	}
	for _, r := range refs {
		if f.ix.fileLocked(r.uri).decls[r.idx].Kind != KindPackage {
			return false
		}
	}
	return true
}

// isAnchor reports whether occ is the query position or the target's own
// declaration site, which are never dropped.
func (f *occurrenceFilter) isAnchor(uri string, occ occurrence) bool {
	if uri == f.qURI && int(occ.line) == f.qLine && f.qChar >= int(occ.character) && f.qChar <= int(occ.character)+len(f.name) {
		return true
	}
	return uri == f.declURI && int(occ.line) == f.declLine && int(occ.character) == f.declCharacter
}

// qualifiedElsewhere reports whether qualifier::name resolves, and to
// nothing that is a target.
func (f *occurrenceFilter) qualifiedElsewhere(qualifier string) bool {
	if v, ok := f.qualMemo[qualifier]; ok {
		return v
	}
	refs, ok := f.ix.lookupQualifiedRefsLocked(qualifier, f.name)
	v := ok && !slices.ContainsFunc(refs, func(r declRef) bool { return f.targets[r] })
	f.qualMemo[qualifier] = v
	return v
}

// shadowed reports whether a bare occ is hidden by a local declaration:
// the innermost enclosing scope that declares name at all declares only
// something other than the target, which by the LRM hides any imported
// or compilation-unit name. Finding a target there, or no such scope,
// reports false.
//
// That innermost scope is the narrowest container parenting one of
// localDecls that contains occ, the same answer a walk up occ's scope
// chain gives, without scanning the file's declarations. The file-scope
// rung is deliberately not consulted (localDecls excludes it), since a
// same-named file-scope declaration in another file may just be an
// `ifdef variant.
//
// A lexical shadow is proof for both target kinds this filter serves: any
// closer declaration, lexical or inherited, hides a package or file-scope
// name. An inherited one (a class member of an unseen base class) is
// simply not detected, which keeps an extra hit rather than dropping one.
func (f *occurrenceFilter) shadowed(uri string, occ occurrence) bool {
	cands := f.localDecls[uri]
	if len(cands) == 0 {
		return false
	}
	if f.class != "" && occ.inWith() {
		// A name in a "with" clause is looked up in the object's class
		// before the enclosing scope (LRM 18.7).
		return false
	}
	decls := f.ix.fileLocked(uri).decls
	scope := -1
	for _, i := range cands {
		p := decls[i].Parent
		if posWithin(&decls[p], int(occ.line), int(occ.character)) && (scope == -1 || narrower(&decls[p], &decls[scope])) {
			scope = p
		}
	}
	if scope == -1 {
		return false
	}
	for _, i := range cands {
		if decls[i].Parent == scope && f.targets[declRef{uri: uri, idx: i}] {
			return false
		}
	}
	if f.class != "" {
		return f.hidesClassMember(decls, scope, occ)
	}
	return true
}

// hidesClassMember reports whether scope, the innermost scope that declares
// the name and not as the target, proves a bare occ does not denote the class
// member (LRM 23.9, 8.13, 8.24).
//
// Inside a class that is, derives from or might derive from the target's, or
// in an out-of-block method of one, the inherited member is found before any
// enclosing scope, so an outer declaration proves nothing: scope must lie
// within every such class. A method's own local or argument (the "this.x = x"
// shape) does hide the member. When scope is a class declaring the name
// itself, that declaration hides an inherited property; for a method it may
// be an override (LRM 8.20), so it is kept unless the class cannot derive from
// the target's.
func (f *occurrenceFilter) hidesClassMember(decls []Declaration, scope int, occ occurrence) bool {
	s := &decls[scope]
	for i := range decls {
		e := &decls[i]
		var name string
		switch {
		case e.Kind == KindClass:
			name = e.Name
		case (e.Kind == KindFunction || e.Kind == KindTask) && e.ClassScope != "":
			name = e.ClassScope
		default:
			continue
		}
		if i == scope || !posWithin(e, int(occ.line), int(occ.character)) {
			continue
		}
		if !f.ix.derivesLocked(name, f.class) {
			continue
		}
		if !narrower(s, e) {
			return false // scope is outside a class that may inherit the member
		}
	}
	if s.Kind == KindClass && (f.classMember == KindFunction || f.classMember == KindTask) {
		return !f.ix.derivesLocked(s.Name, f.class)
	}
	return true
}

// containerScopeLocked returns d's enclosing container and whether it's
// safe to restrict an occurrence search to that container's span -- see
// ScopedOccurrences for the reasoning.
func (ix *Index) containerScopeLocked(uri string, d *Declaration) (*Declaration, bool) {
	if IsGloballyReferenceable(d.Kind) || d.Parent == -1 {
		return nil, false
	}
	parent := &ix.fileLocked(uri).decls[d.Parent]
	if d.Kind == KindArgument {
		return parent, parent.Kind == KindFunction || parent.Kind == KindTask
	}
	// A local declared in a function or task body is visible only inside it
	// (LRM 6.21, 13.3, 23.9).
	if parent.Kind == KindFunction || parent.Kind == KindTask {
		return parent, true
	}
	if parent.Kind != KindModule && parent.Kind != KindInterface && parent.Kind != KindProgram {
		return nil, false
	}
	return parent, true
}

// connectionOccurrencesLocked returns every named-connection site
// (".name(" or its ".name" implicit-shorthand form, or a "#(.name(...))"
// parameter override) anywhere in the workspace that targets
// containerURI/containerIdx specifically under name -- i.e. every OTHER
// instantiation of the same module/interface/program connecting the same
// port/parameter by name, not just any same-named token. ModuleType is
// matched by resolving it exactly like lookupInstantiationPortRefsLocked's
// own container search, so a same-named-but-different module (e.g. an
// unrelated "leaf2" that also happens to have a "clk" port) is correctly
// excluded.
func (ix *Index) connectionOccurrencesLocked(containerURI string, containerIdx int, name string, kind Kind) []Location {
	bucket := ix.connByName[name]
	if len(bucket) == 0 {
		return nil
	}
	// Collected inline rather than through sortedKeys: this runs for every
	// port and parameter reference query, and the generic helper's map
	// iteration measured slower here.
	uris := make([]string, 0, len(bucket))
	for uri := range bucket {
		uris = append(uris, uri)
	}
	slices.Sort(uris) // map order is nondeterministic; keep results stable

	// A file's sites mostly connect one module type after another (every
	// port of one instantiation, then the next), so the last type's answer
	// is kept rather than walking its declarations again for each site.
	var lastType string
	var lastHit, haveLast bool
	targets := func(moduleType string) bool {
		if !haveLast || moduleType != lastType {
			lastType, haveLast = moduleType, true
			lastHit = slices.ContainsFunc(ix.byName[moduleType], func(q declRef) bool {
				return q.uri == containerURI && q.idx == containerIdx
			})
		}
		return lastHit
	}

	var out []Location
	for _, uri := range uris {
		for _, site := range bucket[uri] {
			if targets(site.ModuleType) {
				out = append(out, Location{URI: uri, Line: site.Line, Character: site.Character, Kind: kind})
			}
		}
	}
	return out
}

// ScopedOccurrencesForInstantiationConnection is ScopedOccurrences'
// counterpart for a named port connection or parameter override at an
// instantiation site (".clk(" or "#(.WIDTH(...))" -- see
// FindInstantiationPort's doc comment for why this needs a separate
// resolution path at all: the connection site has no scope-chain link to
// the instantiated module, so ScopedOccurrences/containerScopeLocked's
// restriction -- which only ever looks INSIDE the declaring module's own
// span -- would either miss every other connection site entirely (they
// live in whichever file instantiates the module, not the module's own
// file) or, without this, fall through to an entirely unscoped raw-text
// search that conflates every same-named token workspace-wide, including
// an unrelated module's own same-named port (e.g. "leaf2"'s own "clk"
// port, a completely different declaration that just happens to share
// the name).
//
// Returns every occurrence of name within moduleName's own declaration
// span (its port-list/param-list site and any in-body reference), UNION
// every OTHER named connection site anywhere in the workspace that
// targets the same (moduleName, name) pair specifically.
func (ix *Index) ScopedOccurrencesForInstantiationConnection(moduleName, name string) []Location {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	refs, ok := ix.lookupInstantiationPortRefsLocked(moduleName, name)
	if !ok {
		return nil
	}

	var out []Location
	for _, ref := range refs {
		d := &ix.fileLocked(ref.uri).decls[ref.idx]
		if container, restrict := ix.containerScopeLocked(ref.uri, d); restrict {
			conn := ix.connectionPositionsLocked(name, ref.uri)
			for _, occ := range ix.occByName[name][ref.uri] {
				if !posWithinBounds(int(occ.line), int(occ.character), container.Line, container.Character, container.EndLine, container.EndCharacter) {
					continue
				}
				if conn[[2]int{int(occ.line), int(occ.character)}] {
					continue
				}
				out = append(out, Location{URI: ref.uri, Line: int(occ.line), Character: int(occ.character), Kind: d.Kind})
			}
		}
		out = append(out, ix.connectionOccurrencesLocked(ref.uri, d.Parent, name, d.Kind)...)
	}
	return dedupLocations(out)
}

// CompleteSymbolsAt returns the first limit distinct declared names starting
// with prefix, in name order, across the whole index -- for general
// identifier completion (types, functions, tasks, classes, packages, enum
// members, ...). It's deliberately not scope-restricted the way
// FindDefinition is: every matching name anywhere in the workspace is a
// candidate, since narrowing that down correctly would need the same
// reachability information a real elaborator has and this lexical index
// doesn't. A name that happens to be declared multiple times (e.g. a
// prototype and its out-of-line body) is only returned once.
//
// The one restriction applied needs no elaborator: a name whose every
// declaration is a class member the cursor, at line and character of uri,
// cannot reach is left out (LRM 8.18). A local member is reached only inside
// its own class, nested classes and out-of-block methods included; a
// protected one also inside a class derived from it.
//
// truncated reports that at least one further match existed beyond limit,
// so the caller can mark its response incomplete. A limit <= 0 means no cap
// (truncated is then always false). The matches are a contiguous run of
// the sorted name list (see sortedNamesLocked), found by binary search, so
// a request costs its result size rather than a pass over every name in
// the workspace -- completion runs on every keystroke.
func (ix *Index) CompleteSymbolsAt(uri string, line, character int, prefix string, limit int) (syms []Symbol, truncated bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	classes := ix.classesAtLocked(uri, line, character)
	return ix.completeLocked(prefix, limit, func(r declRef) bool {
		fd := ix.fileLocked(r.uri)
		d := &fd.decls[r.idx]
		owner := ""
		if d.Parent >= 0 && fd.decls[d.Parent].Kind == KindClass {
			owner = fd.decls[d.Parent].Name
		}
		switch d.Access {
		case "local":
			return owner != "" && classes[owner]
		case "protected":
			for c := range classes {
				if owner == "" || ix.derivesLocked(c, owner) {
					return true
				}
			}
			return false
		}
		return true
	})
}

// derivesLocked reports whether class name is base or derives from it
// through "extends". A chain that reaches a class the index does not hold (a
// type parameter, or a library outside the workspace) may lead anywhere, so
// it counts as deriving.
func (ix *Index) derivesLocked(name, base string) bool {
	seen := map[string]bool{}
	next := []string{name}
	for len(next) > 0 {
		n := next[0]
		next = next[1:]
		if n == base {
			return true
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		found := false
		for _, r := range ix.byName[n] {
			d := &ix.fileLocked(r.uri).decls[r.idx]
			if d.Kind != KindClass {
				continue
			}
			found = true
			if d.Extends != "" {
				next = append(next, d.Extends)
			}
		}
		if !found {
			return true
		}
	}
	return false
}

// completeLocked lists the names starting with prefix, with the declarations
// keep accepts (all of them for nil); a name with none is left out.
func (ix *Index) completeLocked(prefix string, limit int, keep func(declRef) bool) (syms []Symbol, truncated bool) {
	names := ix.sortedNamesLocked()
	i, _ := slices.BinarySearch(names, prefix)
	for ; i < len(names) && strings.HasPrefix(names[i], prefix); i++ {
		refs := ix.byName[names[i]]
		if keep != nil {
			refs = slices.DeleteFunc(slices.Clone(refs), func(r declRef) bool { return !keep(r) })
			if len(refs) == 0 {
				continue
			}
		}
		if limit > 0 && len(syms) == limit {
			return syms, true
		}
		ref := ix.primaryRefLocked(refs)
		d := &ix.fileLocked(ref.uri).decls[ref.idx]
		syms = append(syms, Symbol{Name: names[i], Kind: d.Kind, ReturnType: d.ReturnType(), Args: d.Args()})
	}
	return syms, false
}

// classesAtLocked names the classes whose members a cursor at line and
// character of uri is inside: each class enclosing it, and the class of an
// out-of-block method enclosing it.
func (ix *Index) classesAtLocked(uri string, line, character int) map[string]bool {
	fd := ix.fileLocked(uri)
	var out map[string]bool
	for i := range fd.decls {
		d := &fd.decls[i]
		name := ""
		switch {
		case d.Kind == KindClass:
			name = d.Name
		case d.ClassScope != "":
			name = d.ClassScope
		}
		if name == "" || !declContains(d, line, character) {
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		out[name] = true
	}
	return out
}

// declContains reports whether line and character fall within d's range.
func declContains(d *Declaration, line, character int) bool {
	if line < d.Line || line > d.EndLine {
		return false
	}
	if line == d.Line && character < d.Character {
		return false
	}
	return line != d.EndLine || character <= d.EndCharacter
}

// childRefsLocked returns every declRef that's a direct child of the
// declaration at (uri, containerIdx) and named name -- the shared
// primitive behind qualified (Pkg::name) lookup, import-based
// (wildcard/specific) resolution, and instantiation port lookup.
//
// Children come from two places. Most are in the container's own bucket,
// carrying its index as their Parent. The rest arrived through an
// `include in the container's body: those live in the included file's
// bucket at file scope (Parent -1), since Parent can't point across
// files, and membersOf is what remembers they're members at all (see
// memberLink). Whether a package member was typed inline or textually
// included is a source-organization detail; after preprocessing both are
// members of the same package scope, so both are found here.
func (ix *Index) childRefsLocked(uri string, containerIdx int, name string) []declRef {
	var out []declRef
	f := ix.fileLocked(uri)
	for _, i := range f.named(name) {
		if f.decls[i].Parent == containerIdx {
			out = append(out, declRef{uri: uri, idx: i})
		}
	}
	for _, l := range ix.membersOf[declRef{uri: uri, idx: containerIdx}] {
		if !ix.containerStillNamedLocked(uri, containerIdx, l.ContainerName) {
			continue
		}
		included := ix.fileLocked(l.IncludedURI)
		for _, i := range included.named(name) {
			// Only file scope: nesting *within* the included file is
			// tracked normally, so a typedef inside a class inside the
			// header is that class's child, not the container's.
			if included.decls[i].Parent != -1 {
				continue
			}
			// The same header included by two different files yields two
			// links to one bucket.
			if ref := (declRef{uri: l.IncludedURI, idx: i}); !slices.Contains(out, ref) {
				out = append(out, ref)
			}
		}
	}
	return out
}

// lookupInEnclosingContainersRefsLocked resolves word from inside a file
// whose own content was `include d into some container's body: the
// mirror of childRefsLocked's extra step. A declaration written in such a
// header is lexically inside that package/class/module, so the rest of
// that scope is visible to it -- its siblings typed inline in the file
// that opens the container, the members of its *other* headers (one
// childRefsLocked call reaches both), and whatever the container itself
// imports.
//
// Container members are preferred over the container's imports, matching
// the LRM's rule that a real declaration in a scope shadows a name a
// wildcard import merely makes visible there.
func (ix *Index) lookupInEnclosingContainersRefsLocked(uri, word string) ([]declRef, bool) {
	var out []declRef
	for _, l := range ix.containerOf[uri] {
		if !ix.containerStillNamedLocked(l.ContainerURI, l.ContainerIdx, l.ContainerName) {
			continue
		}
		refs := ix.childRefsLocked(l.ContainerURI, l.ContainerIdx, word)
		if len(refs) == 0 {
			refs = ix.containerImportRefsLocked(l.ContainerURI, l.ContainerIdx, word)
		}
		for _, ref := range refs {
			if !slices.Contains(out, ref) {
				out = append(out, ref)
			}
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// containerImportRefsLocked resolves word through the imports visible
// inside the container at (containerURI, containerIdx) -- the container's
// own body imports plus its file's file-scope ones, the same visibility
// importVisibleAtLocked computes for a position, minus the position (a
// caller here is in a different file entirely, so there's no container-
// ancestor chain of its own to walk). Kind and member matching mirror
// lookupInImportsRefsLocked, which does the same job for imports written
// in the referencing file itself.
func (ix *Index) containerImportRefsLocked(containerURI string, containerIdx int, word string) []declRef {
	var out []declRef
	for _, imp := range ix.importsByURI[containerURI] {
		if imp.Parent != containerIdx && imp.Parent != -1 {
			continue
		}
		out = appendUniqueRefs(out, ix.importMemberRefsLocked(imp, word)...)
	}
	if len(out) == 0 {
		// The import may itself have arrived through a *different*
		// `include into the same container -- the two-header package
		// shape, one header carrying the imports and another using them.
		out = ix.includedImportRefsLocked(containerURI, word)
	}
	return out
}

// lookupQualifiedRefsLocked resolves qualifier::name. qualifier is
// whatever QualifierAt returns -- the single identifier immediately
// before the final "::" -- so for a doubly-scoped reference like
// "pa_pkg::en_States::S_BAZ" it's always "en_States", never "pa_pkg";
// QualifierAt has no notion of a longer chain, and doesn't need one, by
// construction of the KindTypedef case below.
func (ix *Index) lookupQualifiedRefsLocked(qualifier, name string) ([]declRef, bool) {
	var out []declRef
	for _, qref := range ix.byName[qualifier] {
		qd := &ix.fileLocked(qref.uri).decls[qref.idx]
		switch qd.Kind {
		case KindClass, KindPackage:
			out = append(out, ix.childRefsLocked(qref.uri, qref.idx, name)...)
		case KindTypedef:
			// An enum type name is the one case SV lets a typedef stand as
			// a "::" qualifier (LRM 6.19.9's "MyEnum::MEMBER", optionally
			// itself further prefixed "pkg::MyEnum::MEMBER" -- collapsed to
			// just "MyEnum" here per this function's own doc comment).
			// Enum members are recorded parented to the typedef's OWN
			// parent, not the typedef itself (see addDecl's comment on
			// *ast.Typedef), so the search targets qd.Parent, restricted to
			// KindEnumMember to avoid matching an unrelated same-named
			// sibling declared in the same enclosing scope (e.g. a
			// localparam that happens to share the enum member's name).
			for _, ref := range ix.childRefsLocked(qref.uri, qd.Parent, name) {
				if ix.fileLocked(ref.uri).decls[ref.idx].Kind == KindEnumMember {
					out = append(out, ref)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// lookupInstantiationPortRefsLocked resolves portName against any of
// moduleName's own children named portName -- not Kind-restricted, so it
// resolves a KindPort child (a named port connection) exactly as well as
// a KindParameter one (a parameter override), whichever moduleName
// actually declares under that name. The primitive behind
// FindInstantiationPort/InstantiationPortInfo, mirroring
// lookupQualifiedRefsLocked's "find container by name globally, then its
// children" shape, but keyed by an instantiation's implicit module-name
// context (see InstantiationPortNameIn/InstantiationParamNameIn) rather
// than an explicit "::" qualifier.
func (ix *Index) lookupInstantiationPortRefsLocked(moduleName, portName string) ([]declRef, bool) {
	var out []declRef
	for _, qref := range ix.byName[moduleName] {
		if !isPortContainer(&ix.fileLocked(qref.uri).decls[qref.idx]) {
			continue
		}
		out = append(out, ix.childRefsLocked(qref.uri, qref.idx, portName)...)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// FindInstantiationPort resolves portName against moduleName's own
// declarations -- a named port connection's port name (".clk(" at an
// instantiation site resolves to leaf's own "clk" port declaration) or,
// identically, a parameter override's name (".WIDTH(" resolves to
// leaf's own "WIDTH" parameter declaration, see
// InstantiationParamNameIn) -- used for go-to-definition/declaration on
// either kind of connection site, neither of which has any scope-chain
// link to the instantiated module at all (the connection site's
// enclosing scope is the instantiating module, not the instantiated
// one). No meaningful declaration/definition split exists for a port or
// parameter, so this single method backs both handlers for both kinds
// of connection.
func (ix *Index) FindInstantiationPort(moduleName, portName string) ([]Location, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	refs, ok := ix.lookupInstantiationPortRefsLocked(moduleName, portName)
	if !ok {
		return nil, false
	}
	return ix.locationsLocked(refs), true
}

// InstantiationPortInfo is FindInstantiationPort's hover counterpart
// (same dual port-connection/parameter-override reuse -- see its doc
// comment), mirroring HoverInfo's shape (the first match's full
// Declaration, not just a Location -- hover wants the real Kind/Detail).
func (ix *Index) InstantiationPortInfo(moduleName, portName string) (Declaration, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	refs, ok := ix.lookupInstantiationPortRefsLocked(moduleName, portName)
	if !ok {
		return Declaration{}, false
	}
	ref := ix.primaryRefLocked(refs)
	return ix.fileLocked(ref.uri).decls[ref.idx], true
}

// lookupModportRefsLocked resolves modportName against interfaceName's own
// modports -- the same "find container by name globally, then its
// children" shape as lookupInstantiationPortRefsLocked, restricted to
// KindInterface (a modport can only ever belong to an interface, unlike an
// instantiation port/param lookup which spans module/interface/program).
func (ix *Index) lookupModportRefsLocked(interfaceName, modportName string) ([]declRef, bool) {
	var out []declRef
	for _, qref := range ix.byName[interfaceName] {
		if ix.fileLocked(qref.uri).decls[qref.idx].Kind != KindInterface {
			continue
		}
		out = append(out, ix.childRefsLocked(qref.uri, qref.idx, modportName)...)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// FindModport resolves modportName against interfaceName's own modport
// declarations -- goto-definition/declaration for the modport-qualifier
// half of "IfaceName.modport", e.g. an interface port's type header or a
// virtual interface handle's type. Mirrors FindInstantiationPort.
func (ix *Index) FindModport(interfaceName, modportName string) ([]Location, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	refs, ok := ix.lookupModportRefsLocked(interfaceName, modportName)
	if !ok {
		return nil, false
	}
	return ix.locationsLocked(refs), true
}

// ModportInfo is FindModport's hover counterpart, mirroring
// InstantiationPortInfo.
func (ix *Index) ModportInfo(interfaceName, modportName string) (Declaration, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	refs, ok := ix.lookupModportRefsLocked(interfaceName, modportName)
	if !ok {
		return Declaration{}, false
	}
	ref := ix.primaryRefLocked(refs)
	return ix.fileLocked(ref.uri).decls[ref.idx], true
}

// lookupInterfaceMemberRefsLocked resolves memberName against
// interfaceName's own member declarations -- the receiver-instance-typed
// counterpart to lookupModportRefsLocked's receiver-type-typed lookup
// (an interface-typed port/variable's TypeName names the interface itself,
// exactly like a struct-typed one names its typedef). Unlike a struct/union
// field, an interface's own signals are already indexed as ordinary child
// Declarations (KindVariable/KindPort, see scan.go's *ast.Variable case),
// so this is childRefsLocked applied the same way
// lookupInstantiationPortRefsLocked and lookupModportRefsLocked already
// apply it, with no flattening step needed first.
func (ix *Index) lookupInterfaceMemberRefsLocked(interfaceName, memberName string) ([]declRef, bool) {
	var out []declRef
	for _, qref := range ix.byName[interfaceName] {
		if ix.fileLocked(qref.uri).decls[qref.idx].Kind != KindInterface {
			continue
		}
		out = append(out, ix.childRefsLocked(qref.uri, qref.idx, memberName)...)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// FindInterfaceMember resolves memberName -- goto-definition/declaration
// for the signal half of "ifaceInstance.signal", once the instance's own
// declared type (interfaceName) is known. Mirrors FindModport. Unlike
// StructFieldLocation's struct/union case, an interface member's own
// Declaration already carries a real position, so no separate
// typedef-and-Fields lookup is needed here.
func (ix *Index) FindInterfaceMember(interfaceName, memberName string) ([]Location, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	refs, ok := ix.lookupInterfaceMemberRefsLocked(interfaceName, memberName)
	if !ok {
		return nil, false
	}
	return ix.locationsLocked(refs), true
}

// InterfaceMemberInfo is FindInterfaceMember's hover counterpart, mirroring
// ModportInfo.
func (ix *Index) InterfaceMemberInfo(interfaceName, memberName string) (Declaration, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	refs, ok := ix.lookupInterfaceMemberRefsLocked(interfaceName, memberName)
	if !ok {
		return Declaration{}, false
	}
	ref := ix.primaryRefLocked(refs)
	return ix.fileLocked(ref.uri).decls[ref.idx], true
}

// InterfaceMembers returns interfaceName's own signal-shaped members
// (KindVariable/KindPort children) rendered as ports, mirroring
// StructFields' shape -- used for completion after "ifaceInstance." once
// the receiver's declared type has resolved to an interface, the same way
// StructFields already backs completion after a struct/union-typed
// receiver. Modports and any other non-signal child (a nested function/
// task, a parameter) are deliberately excluded: they aren't what
// "ifaceInstance.word" ever refers to.
func (ix *Index) InterfaceMembers(interfaceName string) ([]Port, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	found := false
	var ports []Port
	for _, qref := range ix.byName[interfaceName] {
		if ix.fileLocked(qref.uri).decls[qref.idx].Kind != KindInterface {
			continue
		}
		found = true
		decls := ix.fileLocked(qref.uri).decls
		for i := range decls {
			m := &decls[i]
			if m.Parent != qref.idx {
				continue
			}
			if m.Kind != KindVariable && m.Kind != KindPort {
				continue
			}
			ports = append(ports, Port{Name: m.Name, Detail: m.Detail})
		}
	}
	return ports, found
}

// lookupSelfRefLocked reports whether (line, character) falls directly
// within some declaration in uri named word -- resolving a click on a
// declaration's own name to itself. Deliberately separate from (and
// checked before) lookupInScopeRefsLocked's walk, which starts from
// innermostContaining and so only ever finds a match by looking for a
// *child* of some enclosing container -- it has no path to a match for a
// declaration that has no enclosing container of its own at all.
func (ix *Index) lookupSelfRefLocked(uri string, line, character int, word string) ([]declRef, bool) {
	f := ix.fileLocked(uri)
	for _, i := range f.named(word) {
		if posWithin(&f.decls[i], line, character) {
			return []declRef{{uri: uri, idx: i}}, true
		}
	}
	return nil, false
}

// lookupInScopeRefsLocked walks outward from the container enclosing
// (line, character), innermost first, through file scope (parent -1).
// A type is visible only after its declaration (LRM 6.18). Return the
// nearest later declarations separately so an outer or imported type can
// win, without losing the fallback for a use before any declaration.
func (ix *Index) lookupInScopeRefsLocked(uri string, line, character int, name string) (out, later []declRef) {
	f := ix.fileLocked(uri)
	named := f.named(name)
	for idx := f.innermostContaining(line, character); ; idx = f.decls[idx].Parent {
		out = nil
		visible := false
		for _, i := range named {
			d := &f.decls[i]
			if d.Parent != idx {
				continue
			}
			out = append(out, declRef{uri: uri, idx: i})
			if !d.laterType(line, character) {
				visible = true
			}
		}
		// An earlier forward typedef also makes its definition visible.
		if visible {
			return out, later
		}
		if len(later) == 0 {
			later = out
		}
		if idx == -1 {
			return nil, later
		}
	}
}

// laterType follows svparse's LookupAt inside the declaration as well as above its name.
func (d *Declaration) laterType(line, character int) bool {
	if !d.declaresType() || d.expanded {
		return false
	}
	above := before(line, character, d.Line, d.Character)
	if td, ok := d.ext.(*typedefExt); ok {
		if above && (td.memberLine != 0 || td.memberChar != 0) {
			return before(line, character, td.memberLine, td.memberChar)
		}
		return above || before(line, character, td.dimEndLine, td.dimEndChar)
	}
	return above
}

func (d *Declaration) declaresType() bool {
	return d.Kind == KindTypedef || d.Kind == KindClass || d.Kind == KindParameter && d.Detail == "type"
}

func posWithin(d *Declaration, line, character int) bool {
	return posWithinBounds(line, character, d.Line, d.Character, d.EndLine, d.EndCharacter)
}

func posWithinBounds(line, character, startLine, startChar, endLine, endChar int) bool {
	if before(line, character, startLine, startChar) {
		return false
	}
	return before(line, character, endLine, endChar)
}

// narrower reports whether a's span is nested within (no wider than) b's.
func narrower(a, b *Declaration) bool {
	return !before(a.Line, a.Character, b.Line, b.Character) &&
		!before(b.EndLine, b.EndCharacter, a.EndLine, a.EndCharacter)
}

func before(l1, c1, l2, c2 int) bool {
	if l1 != l2 {
		return l1 < l2
	}
	return c1 < c2
}

// FileDeclarations returns a copy of uri's declarations, in the same order
// and with the same Parent indices scan produced, for building
// a per-file symbol tree (documentSymbol) or filtering by kind
// (foldingRange).
func (ix *Index) FileDeclarations(uri string) []Declaration {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	decls := ix.fileLocked(uri).decls
	out := make([]Declaration, len(decls))
	copy(out, decls)
	return out
}

// IsContainer reports whether kind can hold other declarations, and so
// participates in the scope chain and gets its own folding range.
func IsContainer(kind Kind) bool {
	return isContainerKind(kind)
}

// WorkspaceSymbols returns the first limit declarations whose name contains
// query (case-insensitive substring match -- deliberately more permissive
// than CompleteSymbolsAt's prefix match, since this backs an explicit "jump to
// symbol" search box rather than as-you-type completion, and a picker user
// typing "axi" expects to find AXI_master), across the whole workspace.
// Unlike CompleteSymbolsAt, every declaration site is returned, not
// deduplicated by name.
//
// truncated, and a limit <= 0 meaning no cap, work exactly as in
// CompleteSymbolsAt -- and matter more here, since clients routinely fire an
// empty query the moment the picker opens, which matches every declaration
// in the workspace.
//
// Results order by name, then URI, then position. The trailing position
// tiebreak isn't cosmetic: without it, declarations sharing a name and file
// order by map iteration, so which of them survives the cut differs between
// otherwise identical requests.
func (ix *Index) WorkspaceSymbols(query string, limit int) (syms []SymbolLocation, truncated bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()

	query = strings.ToLower(query)
	top := newTopK(limit, func(a, b SymbolLocation) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := strings.Compare(a.URI, b.URI); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		return cmp.Compare(a.Character, b.Character)
	})
	for name, refs := range ix.byName {
		// strings.ToLower returns its input unchanged, without allocating,
		// when the string has no uppercase -- so this is already free for
		// most names and cheap for the rest. A precomputed lowercase cache
		// was tried here and measured SLOWER (the map hash costs more than
		// the fast path it replaces: -8% on lowercase-heavy names, no
		// measurable gain on camelCase), besides costing a string per
		// distinct name. Don't reintroduce one without a benchmark.
		if query != "" && !strings.Contains(strings.ToLower(name), query) {
			continue
		}
		for _, r := range refs {
			d := &ix.fileLocked(r.uri).decls[r.idx]
			top.push(SymbolLocation{Name: name, Kind: d.Kind, URI: r.uri, Line: d.Line, Character: d.Character})
		}
	}
	return top.sorted()
}

// sortedKeys returns m's keys in ascending order: map iteration order is
// random, and results built from a map have to come out the same on every
// call. Unlike slices.Sorted(maps.Keys(m)) it sizes the slice once up
// front, which matters on the per-request paths that call it.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// urisIn is sortedKeys(bucket) restricted to onlyURI when that's
// non-empty, which document highlight uses to look at one file without
// iterating every file the name occurs in.
func urisIn[V any](bucket map[string]V, onlyURI string) []string {
	if onlyURI == "" {
		return sortedKeys(bucket)
	}
	if _, ok := bucket[onlyURI]; ok {
		return []string{onlyURI}
	}
	return nil
}

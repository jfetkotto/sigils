// Package sv indexes SystemVerilog/Verilog source: declarations, their
// nesting, and the word under a cursor. Declarations come from
// svparse (github.com/jfetkotto/svparse/v2) -- a real lexer, preprocessor
// (macro expansion, conditional compilation, `include resolution), and
// full parser (declarations, expressions, statements, generate constructs,
// assertions) -- via scan, which translates svparse's AST
// into this package's own flat Declaration/Occurrence model. This package
// does no parsing of its own: it's an adapter over svparse's
// output plus the workspace-scoped index/resolution logic (Index) built on
// top of it, the same separation svparse itself uses between its
// token/lexer, ast/parser package pairs.
//
// scan collects declarations, name occurrences and outline structure; nested
// blocks and statements are not indexed here, and ScanResult.File keeps the
// whole tree for internal/semantic. See Index's own doc comment for what
// "scope-aware" means for the lexical index built on top of that.
package sv

import (
	"strconv"
	"strings"

	"github.com/jfetkotto/svparse/v2/ast"
	"github.com/jfetkotto/svparse/v2/lexer"
	"github.com/jfetkotto/svparse/v2/parser"
	"github.com/jfetkotto/svparse/v2/preprocessor"
	svtoken "github.com/jfetkotto/svparse/v2/token"
)

// Kind is what sort of construct a Declaration is. The zero value is no
// kind at all; String gives the SystemVerilog-ish name hover text shows.
type Kind uint8

const (
	KindModule Kind = iota + 1
	KindInterface
	KindProgram
	KindClass
	KindPackage
	KindFunction
	KindTask
	KindTypedef
	KindEnumMember

	// KindPort, KindVariable, and KindParameter are leaf declarations --
	// never containers, never globally referenceable by bare name (see
	// isContainerKind/IsGloballyReferenceable below). Each is parented to
	// its enclosing container like any other declaration, which is what
	// makes it resolvable via the existing scope-chain walk in index.go
	// with no changes to that resolution logic itself.
	KindPort
	KindVariable
	KindParameter

	// KindArgument is a function/task's ANSI-style argument, parented to
	// its subprogram, so it resolves inside the body by the same
	// scope-chain walk and shadows same-named outer declarations there.
	KindArgument

	// KindModport is a leaf too, but unlike KindPort/KindVariable/
	// KindParameter it's never resolvable via the ordinary scope-chain
	// walk at all -- it's only ever reached as a specific interface's own
	// child, via Index.FindModport/ModportInfo (mirroring
	// FindInstantiationPort's "resolve the container by name, then look
	// up its child" shape for a named-port connection).
	KindModport
)

var kindNames = [...]string{
	KindModule:     "module",
	KindInterface:  "interface",
	KindProgram:    "program",
	KindClass:      "class",
	KindPackage:    "package",
	KindFunction:   "function",
	KindTask:       "task",
	KindTypedef:    "typedef",
	KindEnumMember: "enum_member",
	KindPort:       "port",
	KindVariable:   "variable",
	KindParameter:  "parameter",
	KindArgument:   "argument",
	KindModport:    "modport",
}

// String returns the kind's name as hover text shows it, e.g. "module".
func (k Kind) String() string {
	if int(k) < len(kindNames) {
		return kindNames[k]
	}
	return "Kind(" + strconv.Itoa(int(k)) + ")"
}

// isContainerKind reports whether k can hold other declarations and so
// participates in the container stack / scope chain.
func isContainerKind(k Kind) bool {
	switch k {
	case KindModule, KindInterface, KindProgram, KindClass, KindPackage, KindFunction, KindTask:
		return true
	}
	return false
}

// IsGloballyReferenceable reports whether k is realistically referenceable
// by bare name from anywhere in the workspace without a package/class
// qualifier. Bare functions/tasks/typedefs need a qualifier or
// module-local visibility, so they're deliberately excluded from
// unqualified, out-of-scope global fallback -- see Index.FindDefinition.
func IsGloballyReferenceable(k Kind) bool {
	switch k {
	case KindModule, KindInterface, KindProgram, KindClass, KindPackage:
		return true
	}
	return false
}

// TypedefKind is what a typedef's underlying type is -- see
// Declaration.TypedefKind.
type TypedefKind string

const (
	TypedefAlias  TypedefKind = "alias"
	TypedefEnum   TypedefKind = "enum"
	TypedefStruct TypedefKind = "struct"
	TypedefUnion  TypedefKind = "union"
)

// Declaration is a named construct found while scanning a source file.
// Parent is an index into the same []Declaration slice within the same
// file's bucket (see scan), or -1 if the declaration is at file (top)
// scope -- including the first declaration on the far side of an
// `include boundary, whose lexical parent lives in a different file (see
// declarationsFromAST).
//
// Only what most declarations carry is stored inline. Everything specific
// to one kind (a container's port list, a function's arguments, a
// typedef's body, an enum member's value, a parameter's default) sits in
// a separate per-kind struct reached through ext and read through the
// accessor methods below, which return the zero value for any other kind.
// The bulk of a real workspace's declarations are ports and variables,
// which have no such data at all; keeping it inline would give every
// declaration room for all of it (352 bytes each), copied in every loop over a
// file's declarations.
type Declaration struct {
	Kind Kind
	// Prototype is true for a function/task declared with no body ("extern
	// function ...;", "virtual"/"pure virtual function ...;", or a DPI
	// import). It's what distinguishes goto-declaration from
	// goto-definition for those; everything else has no such split.
	Prototype    bool
	expanded     bool // macro positions cannot order a type against its uses
	Name         string
	Line         int // zero-based, matching LSP Position
	Character    int // zero-based, start of Name
	EndLine      int
	EndCharacter int
	Parent       int

	// TypeName holds a port's, variable's or argument's declared type's
	// bare name ("" otherwise) -- e.g. "logic" for a plain net, or
	// "ty_bundle" for a struct/union typedef reference. It's what backs
	// struct-member completion after "receiver.": Index.StructFields looks
	// TypeName up against the workspace's typedefs, and a name that turns
	// out to be a builtin keyword (like "logic") or a non-struct/union
	// typedef is expected to simply fail to match there -- no
	// special-casing of builtins is needed here, this is populated
	// unconditionally from ast.Type.Name. KindParameter isn't covered even
	// though a struct-typed parameter is possible in principle ("parameter
	// my_struct_t P = ...") -- convertParams never fed this, following
	// Detail's own precedent of treating parameters separately; left as
	// follow-on work if that gap turns out to matter in practice.
	TypeName string

	// Detail holds a human-readable rendering of this declaration's type
	// (Kind == KindPort: direction+type, e.g. "input logic [7:0]", the
	// same rendering already used for the enclosing module's own Ports
	// list entry, see Port.Detail/portDetail; Kind == KindVariable: just
	// the type, e.g. "logic [7:0]" or "pkg_types::bus_t" -- formatType's
	// rendering of TypeName, since a plain variable has no direction to
	// prefix; Kind == KindParameter: just the type, e.g. "int", "" if
	// untyped -- see Default for the piece portEntry-style rendering can't
	// fold in) -- attached to the declaration's own individual entry (not
	// just its container's list) so hovering it, wherever it's referenced,
	// has something to show.
	Detail string

	// Access is "local" or "protected" for a class member declared so, ""
	// otherwise (LRM 8.18). Completion leaves out a member the cursor
	// cannot reach.
	Access string

	// ClassScope is the class of an out-of-block method definition, "C" in
	// "function C::m", "" otherwise (LRM 8.24). Its body sees the class's
	// local members.
	ClassScope string

	// Extends is a class's base class, by its bare name, "" for none. It is
	// what completion follows to tell a derived class, which sees the base's
	// protected members, from any other (LRM 8.18).
	Extends string

	// ext is one of *containerExt, *subprogramExt, *typedefExt,
	// *enumMemberExt or *parameterExt, or nil when the declaration has no
	// kind-specific data. See declaration.go.
	ext any
}

// Port is one entry from a module/interface/program's ANSI port list, or a
// function/task's argument list (see Declaration.Args). Detail is a
// human-readable direction+type rendering (e.g. "input logic [7:0]") for
// use as completion-item documentation -- reconstructed from svparse's
// parsed ast.Type, not a token-for-token echo of the source.
type Port struct {
	Name   string
	Detail string

	// Line and Character locate the field's own name in source, populated
	// only for a struct/union typedef's Declaration.Fields (see
	// structUnionFields). A field has no Declaration of its own, so this is
	// the only record of where it was declared, and
	// Index.ScopedOccurrencesForStructField needs it to include the
	// declaration site in find-references and rename -- without it, renaming
	// a field would rewrite every access and leave the declaration behind.
	// Left zero for a container's Ports/Params, each of which already has
	// its own Declaration entry carrying position.
	Line      int
	Character int
}

// importDecl records one "import pkg::name;" / "import pkg::*;" as a
// side-channel entry, not a Declaration -- see addDecl's doc comment for
// why an import isn't given its own Kind. Parent uses the same
// same-bucket-index convention as Declaration.Parent (-1 = file scope),
// which is what lets an import's visibility compose with the ordinary
// container-ancestor walk resolveRefsLocked already does for name
// shadowing, instead of needing a separate scope model.
type importDecl struct {
	Package         string
	Line, Character int
	Member          string // "*" for wildcard, or one specific imported name
	Parent          int
}

// connectionSite records one named port connection or parameter override
// at an instantiation site (".clk(sig)", ".clk" implicit shorthand, or
// "#(.WIDTH(8))") -- a side-channel entry, not a Declaration, for the
// same reason importDecl is one: a connection doesn't declare a new
// name, it references an existing one on ModuleType (recorded as
// written, not yet resolved against the index). Line/Character are the
// connection's own name token (not the preceding "."), matching where
// WordAt/rename expect a name to start -- see svparse's
// PortConnection/ParamOverride Position convention.
type connectionSite struct {
	ModuleType      string
	Name            string
	Line, Character int
}

// scan returns text's declarations -- bucketed by the file each one
// actually belongs to, see declarationsFromAST -- every identifier
// occurrence in it, and every preprocessing/parsing error recorded along
// the way, also bucketed by file (see ScanResult). Index.SetFile uses this
// to populate all three.
//
// Declarations and occurrences deliberately come from different token
// streams. Occurrences (references/rename/documentHighlight) come from
// svparse's raw, unexpanded lexer output -- every occurrence position is
// real, editable text in this exact file, which matters for rename
// correctness. Declarations come from the full preprocess+parse pipeline,
// so they reflect real macro/conditional-compilation state and carry real
// types -- diagnostics are this pipeline's own by-product, not a separate
// pass.
//
// resolver, if non-nil, resolves `include directives during preprocessing
// (see IncludeResolver) -- pass nil for standalone/test use where
// cross-file includes aren't relevant; a bare `include then becomes a
// recorded (non-fatal) preprocessing error instead of pulling in content.
//
// opts.InitialMacros seeds object-like macros as if `defined before text's
// first token -- the workspace's captured `+define+` entries (see
// workspace.FilelistDiscoverer.Defines), so a company-wide flag can gate
// an `ifdef the same way an in-source `define would. It is nil where none
// apply. A file that starts from the definitions of the files before it has
// them in opts too.
func scan(uri, text string, resolver IncludeResolver, opts preprocessor.Options) ScanResult {
	lexToks, _ := lexer.Lex(text) // lex errors don't block occurrence collection -- best-effort on malformed/mid-edit text
	res := ScanResult{Occurrences: occurrencesFromSVParseTokens(lexToks)}

	opts.KeepComments = true
	pre := preprocessor.PreprocessDetailed(uri, text, resolver, opts)
	ppToks, ppErrs := pre.Tokens, pre.Errors
	f, parseErrs := parser.Parse(uri, ppToks)
	res.Directives = directiveComments(pre.Comments)
	res.macros, res.did = pre.Macros, effect{pre.References, pre.Written, pre.Cleared}

	res.Diagnostics = diagnosticsByFile(uri, ppErrs, parseErrs)
	if resolver != nil {
		// Every header read in this scan gets an entry, empty if its text is
		// clean here, so a rescan of its includer clears an error the header
		// no longer has: a header's own scan does not report its diagnostics
		// when a file of the unit includes it (see Index.SetFile).
		for _, inc := range resolver.Resolved() {
			if _, ok := res.Diagnostics[inc]; !ok {
				res.Diagnostics[inc] = nil
			}
		}
	}
	res.Decls, res.imports, res.connections, res.links = declarationsFromAST(f)
	res.File = f
	res.Structure = structureFromAST(f)
	if opts.Macros != nil {
		relocateInherited(&res, uri, ppToks)
	}
	return res
}

// ScanResult is everything one scan call produces. Every map is keyed by
// the URI each entry belongs to, which for anything reached through an
// `include is the included file rather than the one scanned.
type ScanResult struct {
	// macros are the definitions in force at the end of the file, and did what
	// its preprocessing depended on and changed, when that was asked for.
	macros *preprocessor.Macros
	did    effect

	// Decls holds each file's declarations, with Parent indices scoped to
	// that file's own slice -- see declarationsFromAST.
	Decls map[string][]Declaration
	// Occurrences holds every identifier token in the scanned file itself,
	// from its raw, unexpanded text.
	Occurrences []Occurrence
	// Diagnostics holds each file's preprocessing and parsing errors,
	// always with an entry (possibly empty) for the scanned file.
	Diagnostics map[string][]Diagnostic
	// File is the parsed tree of the scanned file, with the content of its
	// `include d files inlined. The semantic layer (see internal/semantic)
	// builds its compilation from these.
	File *ast.File
	// Structure lists the scanned file's own processes and generate
	// constructs, for the outline.
	Structure []Structure
	// Directives are the comments that carry lint directives
	// ("// svparse: disable=rule"), the only comments the semantic layer
	// reads.
	Directives []preprocessor.Comment

	// imports, connections and links are the side channels only Index
	// consumes: import statements (see importDecl), named instantiation
	// connections (see connectionSite) and cross-`include container
	// membership (see memberLink).
	imports     map[string][]importDecl
	connections map[string][]connectionSite
	links       []memberLink
}

// Diagnostic is a single preprocessing or parsing problem svparse
// recorded, deliberately minimal and LSP-agnostic (no Severity/Source --
// those are protocol.Diagnostic formatting decisions, made in
// internal/lspserver) matching how this package avoids depending on glsp
// elsewhere too.
type Diagnostic struct {
	Line      int
	Character int
	Message   string
	// Clause is the IEEE 1800-2023 clause that states the rule, "" for none.
	Clause string
}

// diagnosticsByFile merges svparse's preprocessor and parser error lists
// (both already File-attributed, correctly, across `include boundaries --
// preprocessor.Error includes re-attributed lexer errors too, via
// lexToTokens's own error reporting) into one map keyed by file, seeding
// uri itself with a nil (not absent) entry so a file that used to have
// errors and now has none still gets an entry -- the same reason
// declarationsFromAST seeds buckets[f.Path] up front.
func diagnosticsByFile(uri string, ppErrs []preprocessor.Error, parseErrs []parser.Error) map[string][]Diagnostic {
	diags := map[string][]Diagnostic{uri: nil}
	for _, e := range ppErrs {
		diags[e.File] = append(diags[e.File], Diagnostic{Line: e.Line, Character: e.Character, Message: e.Message, Clause: e.Clause})
	}
	for _, e := range parseErrs {
		diags[e.File] = append(diags[e.File], Diagnostic{Line: e.Line, Character: e.Character, Message: e.Message, Clause: e.Clause})
	}
	return diags
}

// declarationsFromAST walks f's declarations and buckets them by the URI
// each one actually belongs to (ast.Position.File), not just f.Path -- a
// declaration reached via `include is attributed to the included file's
// own bucket, matching how the rest of this package keys everything by
// file (goto-def on a type declared in a shared header should point at the
// header, regardless of which file's scan happened to discover it). Import
// statements (see importDecl) are bucketed the same way, in a parallel map.
//
// Parent indices are always scoped to their own bucket (Declaration.Parent
// is a same-slice index).
// A declaration whose File differs from its lexical parent's -- the first
// declaration on the far side of an `include boundary -- starts a fresh,
// file-scoped (Parent -1) entry in its own bucket, since that flat
// int-index model has no way to express a cross-file Parent link. Nesting
// *within* the included file's own content is still tracked normally from
// that point on.
//
// The membership that crossing loses isn't discarded, though: each such
// boundary is also recorded as a memberLink in a third parallel channel,
// which is what lets Index resolve a package member declared in an
// `include d header (see Index.membersOf/containerOf). Keeping it beside
// the buckets rather than inside Declaration is deliberate -- every
// existing reader of Parent, from the scope-chain walk to the document
// outline, gets to keep its same-bucket assumption.
func declarationsFromAST(f *ast.File) (map[string][]Declaration, map[string][]importDecl, map[string][]connectionSite, []memberLink) {
	buckets := map[string][]Declaration{f.Path: nil}
	impBuckets := map[string][]importDecl{f.Path: nil}
	connBuckets := map[string][]connectionSite{f.Path: nil}
	var links []memberLink
	walkDecls(f.Decls, f.Path, -1, buckets, impBuckets, connBuckets, &links)
	return buckets, impBuckets, connBuckets, links
}

// memberLink records that the file-scope declarations of IncludedURI were
// lexically inside the container at (ContainerURI, ContainerIdx) -- the
// package/class/module body an `include textually pulled them into.
// ContainerName is carried along so a query can confirm the index still
// denotes the same declaration before trusting the link: a container's
// bucket can be rewritten (and its indices shifted) by a *different*
// file's scan, and a mismatch should degrade to no match rather than
// attach members to whatever declaration now sits at that index.
type memberLink struct {
	ContainerURI  string
	ContainerIdx  int
	ContainerName string
	IncludedURI   string
}

func walkDecls(decls []ast.Decl, uri string, parent int, buckets map[string][]Declaration, impBuckets map[string][]importDecl, connBuckets map[string][]connectionSite, links *[]memberLink) {
	for _, d := range decls {
		declURI := d.Pos().File
		p := parent
		if declURI != uri {
			// Crossing an `include boundary -- see declarationsFromAST.
			// A crossing at file scope (parent -1) records nothing: there's
			// no container to be a member of, and plain file-scope
			// visibility through an `include is already handled by
			// Index.dependsOn.
			if parent != -1 {
				recordMemberLink(links, uri, parent, buckets[uri][parent].Name, declURI)
			}
			p = -1
		}
		addDecl(d, declURI, p, buckets, impBuckets, connBuckets, links)
	}
}

// recordMemberLink appends one container/included-file pair, skipping a
// duplicate -- every declaration in an included header crosses the same
// boundary, so without this a header with 200 typedefs would record the
// same link 200 times. The scan is linear, which is right for a list
// holding one entry per `include inside a container body.
func recordMemberLink(links *[]memberLink, containerURI string, containerIdx int, containerName, includedURI string) {
	for _, l := range *links {
		if l.ContainerURI == containerURI && l.ContainerIdx == containerIdx && l.IncludedURI == includedURI {
			return
		}
	}
	*links = append(*links, memberLink{
		ContainerURI:  containerURI,
		ContainerIdx:  containerIdx,
		ContainerName: containerName,
		IncludedURI:   includedURI,
	})
}

// addDecl converts one AST node into its Declaration(s), appended to
// buckets[uri], recursing into container-shaped nodes' bodies. An
// *ast.Import gets no Declaration of its own -- it doesn't declare a new
// name (the package it names already has its own Declaration elsewhere,
// and a specific-member import names an existing declaration, not a new
// one) -- instead it's appended to impBuckets[uri] as an importDecl side
// channel, consulted only by Index's import-based resolution step. An
// *ast.Instantiation gets a leaf Declaration per instance for its own name
// (so goto-definition/hover/rename on a usage site resolve like any other
// local name), plus its named connections/overrides appended to
// connBuckets[uri] as connectionSite side channels, consulted only by
// Index's instantiation-connection scoping (find-references/rename).
// Node kinds this index has no representation for (constraints, covergroups,
// assertions, clocking blocks, primitives) are skipped here; internal/semantic
// reads them from the tree.
func addDecl(d ast.Decl, uri string, parent int, buckets map[string][]Declaration, impBuckets map[string][]importDecl, connBuckets map[string][]connectionSite, links *[]memberLink) {
	switch n := d.(type) {
	case *ast.Container:
		idx := appendDecl(buckets, uri, Declaration{
			Kind: containerKind(n.ContainerKind), Name: n.Name,
			Line: n.Line, Character: n.Character,
			EndLine: n.EndLine, EndCharacter: n.EndCharacter,
			Parent: parent,
			ext:    newContainerExt(convertPorts(n.Ports), convertParams(n.Params)),
		})
		for _, port := range inheritedPorts(n.Ports) {
			appendDecl(buckets, uri, Declaration{
				Kind: KindPort, Name: port.Name,
				Line: port.Line, Character: port.Character,
				EndLine: port.Line, EndCharacter: port.Character + UTF16Len(port.Name),
				Parent:   idx,
				Detail:   portDetail(port.Direction, port.Type, false, port.Var),
				TypeName: port.Type.Name,
			})
		}
		for _, param := range n.Params {
			appendDecl(buckets, uri, Declaration{
				Kind: KindParameter, Name: param.Name, expanded: param.Expansion != nil,
				Line: param.Line, Character: param.Character,
				EndLine: param.Line, EndCharacter: param.Character + UTF16Len(param.Name),
				Parent: idx,
				Detail: formatType(param.Type),
				ext:    newParameterExt(exprText(param.DefaultExpr)),
			})
		}
		walkDecls(n.Body, uri, idx, buckets, impBuckets, connBuckets, links)

	// Generate constructs add no outline level: their contents belong to the
	// enclosing scope.
	case *ast.GenerateRegion:
		walkDecls(n.Body, uri, parent, buckets, impBuckets, connBuckets, links)
	case *ast.GenerateBlock:
		walkDecls(n.Body, uri, parent, buckets, impBuckets, connBuckets, links)
	case *ast.GenerateIf:
		walkDecls([]ast.Decl{n.Then}, uri, parent, buckets, impBuckets, connBuckets, links)
		if n.Else != nil {
			walkDecls([]ast.Decl{n.Else}, uri, parent, buckets, impBuckets, connBuckets, links)
		}
	case *ast.GenerateFor:
		walkDecls([]ast.Decl{n.Body}, uri, parent, buckets, impBuckets, connBuckets, links)
	case *ast.GenerateCase:
		for i := range n.Items {
			walkDecls([]ast.Decl{n.Items[i].Body}, uri, parent, buckets, impBuckets, connBuckets, links)
		}

	case *ast.Class:
		idx := appendDecl(buckets, uri, Declaration{
			Kind: KindClass, Name: n.Name, expanded: n.Expansion != nil,
			Line: n.Line, Character: n.Character,
			EndLine: n.EndLine, EndCharacter: n.EndCharacter,
			Parent: parent, Extends: n.Extends,
		})
		walkDecls(n.Body, uri, idx, buckets, impBuckets, connBuckets, links)

	case *ast.Package:
		idx := appendDecl(buckets, uri, Declaration{
			Kind: KindPackage, Name: n.Name,
			Line: n.Line, Character: n.Character,
			EndLine: n.EndLine, EndCharacter: n.EndCharacter,
			Parent: parent,
		})
		walkDecls(n.Body, uri, idx, buckets, impBuckets, connBuckets, links)

	case *ast.Function:
		idx := appendDecl(buckets, uri, Declaration{
			Kind: KindFunction, Name: n.Name,
			Line: n.Line, Character: n.Character,
			EndLine: n.EndLine, EndCharacter: n.EndCharacter,
			Parent: parent, Prototype: n.Prototype,
			Access: n.Access, ClassScope: n.Scope,
			ext: newSubprogramExt(formatType(n.ReturnType), convertArgs(n.Args)),
		})
		appendArgDecls(buckets, uri, idx, n.Prototype, n.Args)
		walkSubprogramDecls(n.Prototype, n.Decls, uri, idx, buckets, impBuckets, connBuckets, links)

	case *ast.Task:
		idx := appendDecl(buckets, uri, Declaration{
			Kind: KindTask, Name: n.Name,
			Line: n.Line, Character: n.Character,
			EndLine: n.EndLine, EndCharacter: n.EndCharacter,
			Parent: parent, Prototype: n.Prototype,
			Access: n.Access, ClassScope: n.Scope,
			ext: newSubprogramExt("", convertArgs(n.Args)),
		})
		appendArgDecls(buckets, uri, idx, n.Prototype, n.Args)
		walkSubprogramDecls(n.Prototype, n.Decls, uri, idx, buckets, impBuckets, connBuckets, links)

	case *ast.Typedef:
		// Enum members are recorded parented to the typedef's OWN parent,
		// not the typedef itself -- SV enum members are referenced
		// unqualified in the enclosing scope, not through the enum type's
		// name the way a class's members would be. Struct/union members
		// get no such treatment: they're only reachable through the
		// struct/union type itself (recorded on the Declaration below, as
		// Fields, for hover display). A field access through a receiver of
		// known type ("instance.field") is resolved by the Index (see
		// Declaration.TypeName, Index.StructFields and
		// Index.ScopedOccurrencesForStructField); a longer chain such as
		// "a.b.c" is not resolved.
		var enumLabels, enumValues []string
		if e, ok := n.Underlying.(*ast.Enum); ok {
			enumLabels, enumValues = enumMemberTexts(e.Members)
			for i, m := range e.Members {
				appendDecl(buckets, uri, Declaration{
					Kind: KindEnumMember, Name: m.Name,
					Line: m.Line, Character: m.Character,
					EndLine: m.Line, EndCharacter: m.Character + UTF16Len(m.Name),
					Parent: parent,
					ext:    &enumMemberExt{value: enumValues[i], enumTypedef: n.Name},
				})
			}
		}
		td := Declaration{
			Kind: KindTypedef, Name: n.Name, expanded: n.Expansion != nil,
			Line: n.Line, Character: n.Character,
			EndLine: n.Line, EndCharacter: n.Character + UTF16Len(n.Name),
			Parent: parent,
		}
		var members []ast.Variable
		switch u := n.Underlying.(type) {
		case *ast.TypeAlias:
			td.ext = &typedefExt{kind: TypedefAlias, aliasType: formatType(u.Type)}
		case *ast.Enum:
			td.ext = &typedefExt{kind: TypedefEnum, baseType: formatType(u.BaseType), enumMembers: enumLabels}
		case *ast.Struct:
			members = u.Members
			td.ext = &typedefExt{kind: TypedefStruct, packed: u.Packed, fields: structUnionFields(u.Members)}
		case *ast.Union:
			members = u.Members
			td.ext = &typedefExt{kind: TypedefUnion, packed: u.Packed, fields: structUnionFields(u.Members)}
		}
		if ext, ok := td.ext.(*typedefExt); ok {
			ext.noteTypeBounds(n, members)
		}
		appendDecl(buckets, uri, td)

	case *ast.Variable:
		appendDecl(buckets, uri, Declaration{
			Kind: KindVariable, Name: n.Name,
			Line: n.Line, Character: n.Character,
			EndLine: n.Line, EndCharacter: n.Character + UTF16Len(n.Name),
			Parent:   parent,
			Detail:   formatType(n.Type),
			TypeName: n.Type.Name,
			Access:   n.Access,
		})

	case *ast.Parameter:
		appendDecl(buckets, uri, Declaration{
			Kind: KindParameter, Name: n.Name, expanded: n.Expansion != nil,
			Line: n.Line, Character: n.Character,
			EndLine: n.Line, EndCharacter: n.Character + UTF16Len(n.Name),
			Parent: parent,
			Detail: formatType(n.Type),
			ext:    newParameterExt(exprText(n.DefaultExpr)),
		})

	case *ast.Modport:
		// Reached via walkDecls(n.Body, ...) from the *ast.Container case
		// above -- parent is already the enclosing interface's own index,
		// so this needs no special parenting step, same as KindPort.
		appendDecl(buckets, uri, Declaration{
			Kind: KindModport, Name: n.Name,
			Line: n.Line, Character: n.Character,
			EndLine: n.Line, EndCharacter: n.Character + UTF16Len(n.Name),
			Parent: parent,
			Detail: modportDetail(n.Ports),
		})

	case *ast.Import:
		imp := importDecl{Package: n.Package, Member: n.Member, Parent: parent}
		if n.Expansion == nil {
			imp.Line, imp.Character = n.Line, n.Character
		}
		impBuckets[uri] = append(impBuckets[uri], imp)

	case *ast.Instantiation:
		for _, inst := range n.Instances {
			appendDecl(buckets, uri, Declaration{
				Kind: KindVariable, Name: inst.Name,
				Line: inst.Line, Character: inst.Character,
				EndLine: inst.Line, EndCharacter: inst.Character + UTF16Len(inst.Name),
				Parent:   parent,
				Detail:   n.ModuleType,
				TypeName: n.ModuleType,
			})
			for _, conn := range inst.Connections {
				if conn.Name == "" || conn.Wildcard {
					continue // positional or ".*" -- no specific name to attribute
				}
				connBuckets[uri] = append(connBuckets[uri], connectionSite{
					ModuleType: n.ModuleType, Name: conn.Name,
					Line: conn.Line, Character: conn.Character,
				})
			}
		}
		for _, ov := range n.ParamOverrides { // shared by every instance in this statement, recorded once
			if ov.Name == "" {
				continue // positional override -- no name to attribute
			}
			connBuckets[uri] = append(connBuckets[uri], connectionSite{
				ModuleType: n.ModuleType, Name: ov.Name,
				Line: ov.Line, Character: ov.Character,
			})
		}
	}
}

// appendDecl appends d to buckets[uri] and returns its index within that
// bucket, for use as a child's Parent.
func appendDecl(buckets map[string][]Declaration, uri string, d Declaration) int {
	buckets[uri] = append(buckets[uri], d)
	return len(buckets[uri]) - 1
}

func containerKind(k ast.ContainerKind) Kind {
	switch k {
	case ast.KindInterface:
		return KindInterface
	case ast.KindProgram:
		return KindProgram
	default:
		return KindModule
	}
}

func convertPorts(ports []ast.Port) []Port {
	if len(ports) == 0 {
		return nil
	}
	out := make([]Port, len(ports))
	for i, p := range inheritedPorts(ports) {
		out[i] = Port{Name: p.Name, Detail: portDetail(p.Direction, p.Type, false, p.Var)}
	}
	return out
}

// inheritedPorts is ports as they apply: in an ANSI list, a port written with
// no direction, port kind or data type takes all three from the port before
// it, so "b" in "input logic [3:0] a, b" is "input logic [3:0]" (LRM
// 23.2.2.3). A list with no direction or type at all is a non-ANSI header,
// whose ports are left as they are.
func inheritedPorts(ports []ast.Port) []ast.Port {
	out := make([]ast.Port, len(ports))
	for i, p := range ports {
		if i > 0 && p.Direction == ast.DirUnspecified && !p.Var && bareType(p.Type) {
			prev := out[i-1]
			if prev.Direction != ast.DirUnspecified || prev.Var || !bareType(prev.Type) {
				p.Direction, p.Var, p.Type = prev.Direction, prev.Var, prev.Type
			}
		}
		out[i] = p
	}
	return out
}

// bareType reports whether nothing of t was written.
func bareType(t ast.Type) bool {
	return t.Name == "" && t.Inline == nil && len(t.PackedDims) == 0 && !t.Signed && !t.Unsigned && t.TypeRef == nil
}

// appendArgDecls records each of a function/task's arguments as its own
// KindArgument Declaration parented to the subprogram at idx. A
// prototype's arguments are skipped: its span ends at its name, so they
// would sit outside their own parent, and nothing in a prototype can
// refer to them anyway.
func appendArgDecls(buckets map[string][]Declaration, uri string, idx int, prototype bool, args []ast.Arg) {
	if prototype {
		return
	}
	for _, a := range args {
		if a.Name == "" {
			continue
		}
		appendDecl(buckets, uri, Declaration{
			Kind: KindArgument, Name: a.Name,
			Line: a.Line, Character: a.Character,
			EndLine: a.Line, EndCharacter: a.Character + UTF16Len(a.Name),
			Parent:   idx,
			Detail:   portDetail(a.Direction, a.Type, a.Const, false),
			TypeName: a.Type.Name,
		})
	}
}

// walkSubprogramDecls records the declarations at the head of a function or
// task body, parented to the subprogram: local variables, parameters and
// typedefs (LRM 13.3, 13.4). They are in the subprogram's scope and nowhere
// else (LRM 6.21, 23.9). Declarations in a nested begin/fork block (LRM 9.3.1)
// are scoped to that block, so svparse does not hoist them here and they stay
// unindexed. A prototype has no body.
func walkSubprogramDecls(prototype bool, decls []ast.Decl, uri string, idx int, buckets map[string][]Declaration, impBuckets map[string][]importDecl, connBuckets map[string][]connectionSite, links *[]memberLink) {
	if prototype {
		return
	}
	walkDecls(decls, uri, idx, buckets, impBuckets, connBuckets, links)
}

func convertArgs(args []ast.Arg) []Port {
	if len(args) == 0 {
		return nil
	}
	out := make([]Port, len(args))
	for i, a := range args {
		out[i] = Port{Name: a.Name, Detail: portDetail(a.Direction, a.Type, a.Const, false)}
	}
	return out
}

// convertParams builds Declaration.Params from a container's "#( ... )"
// parameter port list, mirroring convertPorts -- but, unlike convertPorts,
// skips IsLocal ("localparam") entries: this list feeds parameter-override
// completion at an instantiation site, and a localparam entry can never
// legally appear on the right of ".name(value)" there. Detail combines
// type and default ("int = 8") since it's only ever shown as a flat
// completion-item string, unlike the individual per-entry Declaration's
// separate Detail/Default (see addDecl's *ast.Container case), which
// hover needs apart to render in real SV declaration order.
func convertParams(params []ast.Parameter) []Port {
	var out []Port
	for _, p := range params {
		if p.IsLocal {
			continue
		}
		out = append(out, Port{Name: p.Name, Detail: paramDetail(p.Type, p.DefaultExpr)})
	}
	return out
}

func paramDetail(t ast.Type, def ast.Expr) string {
	parts := make([]string, 0, 2)
	if typeText := formatType(t); typeText != "" {
		parts = append(parts, typeText)
	}
	if def != nil {
		parts = append(parts, "= "+exprText(def))
	}
	return strings.Join(parts, " ")
}

// portDetail renders a port's or argument's direction and type as written,
// with "const" before a "const ref" argument (LRM 13.5.2) and "var" after
// the direction of a variable port (LRM 23.2.2.3).
func portDetail(dir ast.Direction, t ast.Type, isConst, isVar bool) string {
	parts := make([]string, 0, 4)
	if isConst {
		parts = append(parts, "const")
	}
	if dir != ast.DirUnspecified {
		parts = append(parts, string(dir))
	}
	if isVar {
		parts = append(parts, "var")
	}
	if typeText := formatType(t); typeText != "" {
		parts = append(parts, typeText)
	}
	return strings.Join(parts, " ")
}

// modportDetail renders a modport's port list for hover display, e.g.
// "input req, output gnt" -- portDetail's direction-then-name shape one
// level removed, since a modport port has no type of its own, only a
// direction and the name of a signal it exposes.
func modportDetail(ports []ast.ModportPort) string {
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		if p.Direction != ast.DirUnspecified {
			parts = append(parts, string(p.Direction)+" "+p.Name)
		} else {
			parts = append(parts, p.Name)
		}
	}
	return strings.Join(parts, ", ")
}

// formatType renders t as a human-readable string (e.g. "logic [7:0]",
// "unsigned int", "my_pkg::my_type_t") for use in Port.Detail -- a
// presentation reconstruction, not a token-for-token echo of the source
// (dimension bounds are printed from their parsed expressions with
// ast.ExprString, so no original whitespace is preserved).
func formatType(t ast.Type) string {
	var b strings.Builder
	if t.Signed {
		b.WriteString("signed ")
	} else if t.Unsigned {
		b.WriteString("unsigned ")
	}
	if t.PackageQualifier != "" {
		b.WriteString(t.PackageQualifier)
		b.WriteString("::")
	}
	if t.InterfacePort != "" {
		b.WriteString(t.InterfacePort)
		b.WriteString(".")
	}
	b.WriteString(t.Name)
	for _, d := range t.PackedDims {
		b.WriteString(" [")
		if d.Wildcard {
			b.WriteString("*")
		} else {
			b.WriteString(exprText(d.LeftExpr))
		}
		if d.RightExpr != nil {
			b.WriteString(":")
			b.WriteString(exprText(d.RightExpr))
		}
		b.WriteString("]")
	}
	return b.String()
}

// exprText renders a parsed expression as hover and completion text, "" for
// none.
func exprText(e ast.Expr) string {
	if e == nil {
		return ""
	}
	return ast.ExprString(e)
}

// noteTypeBounds records where lookup inside the typedef differs from
// comparing the use with its name. Only positions in this file count.
func (ext *typedefExt) noteTypeBounds(n *ast.Typedef, members []ast.Variable) {
	if len(members) > 0 {
		pos := members[0].Type.Pos()
		if pos.File == n.File && pos.Expansion == nil {
			ext.memberLine, ext.memberChar = pos.Line, pos.Character
		}
	}
	for _, dim := range n.UnpackedDims {
		for _, expr := range []ast.Expr{dim.LeftExpr, dim.RightExpr} {
			if expr != nil {
				pos := expr.Pos()
				if pos.File == n.File && pos.Expansion == nil && before(ext.dimEndLine, ext.dimEndChar, pos.EndLine, pos.EndCharacter) {
					ext.dimEndLine, ext.dimEndChar = pos.EndLine, pos.EndCharacter
				}
			}
		}
	}
}

// structUnionFields converts a struct/union typedef's member list for
// Declaration.Fields, mirroring convertPorts -- a struct/union field and
// a port share the identical name+type-detail shape. Unpacked dims on a
// field aren't rendered, the same limitation Port.Detail already has for
// ports/args.
func structUnionFields(members []ast.Variable) []Port {
	if len(members) == 0 {
		return nil
	}
	out := make([]Port, len(members))
	for i, m := range members {
		pos := m.Pos()
		out[i] = Port{Name: m.Name, Detail: formatType(m.Type), Line: pos.Line, Character: pos.Character}
	}
	return out
}

// enumMemberTexts computes, for each enum member in order, a typedef-body
// label ("NAME" or "NAME = value") and the member's bare value text alone
// (used for individual enum-member hover) -- one pass so the two can
// never disagree. A written value is echoed as-is; an unwritten value is
// the LRM 6.19 auto-increment default (previous value + 1, or 0 for the
// first member) computed from a running counter that re-anchors on every
// explicit value that's a single plain base-10 integer literal ("5", not
// "8'h2" or "WIDTH-1") -- so "{FOO=0, BAR, BAZ=10, QUX}" yields BAR=1 and
// QUX=11, each continuing from its nearest preceding explicit or computed
// value. A non-integer-literal explicit value breaks the chain (known =
// false): subsequent unlabeled members are left with no computed value
// ("" / bare name) rather than guess, since this package does no real
// constant-expression evaluation.
func enumMemberTexts(members []ast.EnumMember) (labels, values []string) {
	labels = make([]string, len(members))
	values = make([]string, len(members))
	next := 0
	known := true
	for i, m := range members {
		var value string
		if m.ValueExpr != nil {
			value = exprText(m.ValueExpr)
			if n, err := strconv.Atoi(value); err == nil {
				next, known = n+1, true
			} else {
				known = false
			}
		} else if known {
			value = strconv.Itoa(next)
			next++
		}
		values[i] = value
		if value != "" {
			labels[i] = m.Name + " = " + value
		} else {
			labels[i] = m.Name
		}
	}
	return labels, values
}

// occurrencesFromSVParseTokens collects every identifier-like token
// (KindIdent, KindKeyword, and KindSystemIdent -- e.g. "$display") as an
// Occurrence. Keywords are included deliberately, as they are not told apart
// from identifiers at the lexical level -- an unrestrained ScopedOccurrences query on a word like
// "module" simply won't resolve to any Declaration and so is harmless.
// Identical identifier text within one file (a signal like "clk" might be
// referenced hundreds of times) is interned to a single string so storing
// every occurrence -- not just declarations -- doesn't multiply memory use
// by the number of references; see Index's doc comment for why occurrence
// data is kept at all.
func occurrencesFromSVParseTokens(toks []svtoken.Token) []Occurrence {
	seen := make(map[string]string)
	intern := func(text string) string {
		s, ok := seen[text]
		if !ok {
			// A copy: a name stays an occByName key after this version of
			// the file is replaced while another file uses it, and token
			// text may be a slice of the whole source.
			s = strings.Clone(text)
			seen[s] = s
		}
		return s
	}

	// withEnd is the index of the token that closes the "with" clause being
	// walked, or -1 outside one. Names in a randomize "with" constraint block
	// or an array method's "with" expression are looked up in the object's
	// class before the enclosing scope (LRM 18.7), so a bare name there is
	// not provably the enclosing scope's declaration.
	withEnd := -1

	out := make([]Occurrence, 0, len(toks))
	for i, t := range toks {
		if t.Kind == svtoken.KindKeyword && t.Text == "with" && i > withEnd {
			withEnd = withClauseEnd(toks, i+1)
		}
		if t.Kind != svtoken.KindIdent && t.Kind != svtoken.KindKeyword && t.Kind != svtoken.KindSystemIdent {
			continue
		}
		occ := Occurrence{Name: intern(t.Text), Line: t.Line, Character: t.Character}
		// Occurrence.Receiver, read off the token stream rather than the
		// line text sv.DotReceiverAt works on -- which makes it both
		// cheaper (no per-query re-derivation) and stricter about nothing
		// but token adjacency, so "a . b" is recognized too. A named port
		// connection (".clk(sig)") records no receiver, having no
		// identifier before its dot; a hierarchical reference
		// ("u_inst.sig") records one, harmlessly, since it simply won't
		// resolve to a struct type later. "this.x" and "super.x" record
		// the keyword (LRM 8.11, 8.15). A select or call result before
		// the dot ("a[i].x", "f().x") records ReceiverUnknown, so such a
		// member select is never mistaken for a bare use.
		if i >= 2 && toks[i-1].Kind == svtoken.KindDot {
			switch prev := toks[i-2]; {
			case prev.Kind == svtoken.KindIdent, prev.Kind == svtoken.KindKeyword && (prev.Text == "this" || prev.Text == "super"):
				occ.Receiver = intern(prev.Text)
			case prev.Kind == svtoken.KindRParen, prev.Kind == svtoken.KindRBrack:
				occ.Receiver = ReceiverUnknown
			}
		}
		// Occurrence.NamedArg: "(.name(" or ", .name(".
		if i >= 2 && i+1 < len(toks) && toks[i-1].Kind == svtoken.KindDot &&
			(toks[i-2].Kind == svtoken.KindLParen || toks[i-2].Kind == svtoken.KindComma) &&
			toks[i+1].Kind == svtoken.KindLParen {
			occ.NamedArg = true
		}
		// Occurrence.Qualifier: "pkg::name" records "pkg" the same way.
		// "$unit::name" lexes "$unit" as a system identifier and is
		// recorded too, so it is never mistaken for a bare use, and so are
		// "super::", "this::" and "local::" (LRM 8.15, 8.23, 18.7.1) and a
		// parameterized class scope, "C#(8)::name", which records "C".
		if i >= 2 && toks[i-1].Kind == svtoken.KindColonColon {
			switch prev := toks[i-2]; {
			case prev.Kind == svtoken.KindIdent, prev.Kind == svtoken.KindSystemIdent,
				prev.Kind == svtoken.KindKeyword && (prev.Text == "super" || prev.Text == "this" || prev.Text == "local"):
				occ.Qualifier = intern(prev.Text)
			case prev.Kind == svtoken.KindRParen:
				if c := specialisedClassAt(toks, i-2); c != "" {
					occ.Qualifier = intern(c)
				}
			}
		}
		occ.InWith = i <= withEnd
		out = append(out, occ)
	}
	return out
}

// withClauseEnd returns the index of the last token of the "with" clause whose
// first token after the keyword is toks[from]: a parenthesised expression
// and/or a braced constraint block, as in "randomize(v) with (a) { a < v; }".
// It is from-1 when no group follows.
func withClauseEnd(toks []svtoken.Token, from int) int {
	end := from - 1
	for from < len(toks) && (toks[from].Kind == svtoken.KindLParen || toks[from].Kind == svtoken.KindLBrace) {
		open, closeKind := toks[from].Kind, svtoken.KindRParen
		if open == svtoken.KindLBrace {
			closeKind = svtoken.KindRBrace
		}
		depth := 0
		j := from
		for ; j < len(toks); j++ {
			switch toks[j].Kind {
			case open:
				depth++
			case closeKind:
				depth--
			}
			if depth == 0 {
				break
			}
		}
		if j >= len(toks) {
			return len(toks) - 1
		}
		end, from = j, j+1
	}
	return end
}

// specialisedClassAt returns the class name of "C#(...)" whose closing
// parenthesis is toks[rparen], or "" when the group is not a parameter value
// list.
func specialisedClassAt(toks []svtoken.Token, rparen int) string {
	depth := 0
	for j := rparen; j >= 0; j-- {
		switch toks[j].Kind {
		case svtoken.KindRParen:
			depth++
		case svtoken.KindLParen:
			depth--
		}
		if depth == 0 {
			if j >= 2 && toks[j-1].Kind == svtoken.KindHash && toks[j-2].Kind == svtoken.KindIdent {
				return toks[j-2].Text
			}
			return ""
		}
	}
	return ""
}

// isIdentChar defers to svparse/token rather than defining a rule of its
// own. unicode.IsLetter/IsDigit would be a looser approximation than
// the ASCII-only production svparse's lexer actually implements (LRM Annex
// A: [a-zA-Z_][a-zA-Z0-9_$]*), and the two disagreeing is not a cosmetic
// difference: it decides what word the cursor sits on, and
// svtoken.IsIdentifier (see IsIdentifier) whether a rename target is
// writable, so accepting a name the lexer will reject means renaming a
// symbol into text that no longer tokenizes -- the symbol then can't be
// found again and the file grows a diagnostic where the rename landed.
func isIdentChar(r rune) bool { return svtoken.IsIdentChar(r) }

// IsIdentifier reports whether name is spelled as a valid SV identifier and
// is not a reserved word -- for validating a proposed rename target before
// generating a WorkspaceEdit for it. A keyword is rejected even though it's
// lexically identifier-shaped: renaming something TO e.g. "logic" would
// produce source no SV compiler accepts.
//
// An escaped identifier ("\foo.bar ", LRM 5.6.1) is a legal SV name that
// this rejects, since it isn't spelled this way -- renaming to one would
// also need the trailing space the escape form requires, so it's left
// unsupported rather than half-supported.
func IsIdentifier(name string) bool {
	return svtoken.IsIdentifier(name) && !IsKeyword(name)
}

// IsKeyword reports whether name is one of SystemVerilog's reserved words
// (IEEE 1800-2023 Annex B). It wraps svparse/token's own Keywords map
// (the same pattern UTF16Len uses) so there is one keyword table, and
// lspserver guards against renaming a keyword occurrence with it --
// ScopedOccurrences deliberately
// includes keyword tokens (see occurrencesFromSVParseTokens), so a rename
// request positioned on one would otherwise happily rewrite every
// occurrence of, say, "module" in the workspace.
func IsKeyword(name string) bool {
	return svtoken.Keywords[name]
}

// directiveComments keeps the comments that can be lint directives, so the
// index does not hold every comment of the workspace for the few that matter.
func directiveComments(all []preprocessor.Comment) []preprocessor.Comment {
	var out []preprocessor.Comment
	for _, c := range all {
		if strings.Contains(c.Text, "svparse:") {
			out = append(out, c)
		}
	}
	return out
}

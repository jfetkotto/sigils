package lspserver

import (
	"fmt"
	"strings"

	"github.com/tliron/glsp"
	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/sv"
)

// TextDocumentHover resolves the identifier under the cursor the same way
// goto-definition does (see sv.Index.HoverInfo) and formats what the
// index knows about it: its kind, its port list if it's a module/
// interface/program, and its argument list (with real parsed types) if
// it's a function/task. hoverResult then appends the semantic model's reading
// of the position (resolved type, width, sign, constant value; see
// withSemantic), which is shown whether or not semanticNavigation is on and
// can be the whole hover when the index knows no declaration.
//
// A named port connection's port name (".clk(" at an instantiation site)
// or a parameter override's name (".WIDTH(") is checked first, mirroring
// resolveWordAt's identical precedence -- see
// sv.Index.InstantiationPortInfo's doc comment for why HoverInfo would
// never find either on its own. A struct/union field access
// ("receiver.field") is checked next, for the same reason -- see
// structFieldHover.
func (s *Server) TextDocumentHover(_ *glsp.Context, params *protocol.HoverParams) (*protocol.Hover, error) {
	text, ok := s.textForURI(params.TextDocument.URI)
	if !ok {
		return nil, nil
	}
	line, character := int(params.Position.Line), int(params.Position.Character)

	uri := params.TextDocument.URI
	word, start, ok := sv.WordAt(text, line, character)
	if !ok {
		// Not on an identifier (a number, an operator): there is no
		// declaration to show, but the expression still has a meaning.
		return s.hoverResult(uri, line, character, "", ""), nil
	}

	toks := s.tokensFor(params.TextDocument.URI, text) // shared by both probes below -- see sv.Tokens
	if moduleName, ok := sv.InstantiationPortNameIn(toks, line, word, start); ok {
		if decl, ok := s.index.InstantiationPortInfo(moduleName, word); ok {
			return s.hoverResult(uri, line, character, word, s.hoverContents(decl)), nil
		}
	}
	if moduleName, ok := sv.InstantiationParamNameIn(toks, line, word, start); ok {
		if decl, ok := s.index.InstantiationPortInfo(moduleName, word); ok {
			return s.hoverResult(uri, line, character, word, s.hoverContents(decl)), nil
		}
	}

	if receiver, receiverStart, ok := sv.DotReceiverAt(text, line, start); ok {
		recvQualifier, recvHasQualifier := sv.QualifierAt(text, line, receiverStart)
		if recv, ok := s.index.HoverInfo(params.TextDocument.URI, line, character, receiver, recvQualifier, recvHasQualifier); ok {
			if hover, ok := s.memberHover(&recv, word); ok {
				return s.withSemantic(hover, uri, line, character, word), nil
			}
		}
	}

	qualifier, hasQualifier := sv.QualifierAt(text, line, start)

	decl, ok := s.index.HoverInfo(params.TextDocument.URI, line, character, word, qualifier, hasQualifier)
	if !ok {
		return s.hoverResult(uri, line, character, word, ""), nil
	}

	return s.hoverResult(uri, line, character, word, s.hoverContents(decl)), nil
}

// hoverResult is the hover for declaration, the index's rendering of what
// the name was declared as (empty when the index does not know it), followed
// by the semantic model's reading of the same position: the resolved type,
// width and constant value of the name or expression under the cursor. The
// two answer different questions (what was written, what it means), so both
// are shown. It returns nil when there is nothing to say.
func (s *Server) hoverResult(uri string, line, character int, word, declaration string) *protocol.Hover {
	var hover *protocol.Hover
	if declaration != "" {
		hover = &protocol.Hover{Contents: protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: declaration}}
	}
	return s.withSemantic(hover, uri, line, character, word)
}

// withSemantic appends the semantic section to hover, creating the hover if
// there is only the semantic part.
func (s *Server) withSemantic(hover *protocol.Hover, uri string, line, character int, word string) *protocol.Hover {
	info, ok := s.sem.Describe(uri, line, character, word)
	if !ok {
		return hover
	}
	section := info.Markdown()
	if section == "" {
		return hover
	}
	if hover == nil {
		return &protocol.Hover{Contents: protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: section}}
	}
	content := hover.Contents.(protocol.MarkupContent)
	content.Value += "\n\n---\n\n" + section
	hover.Contents = content
	return hover
}

// memberHover renders hover text for "receiver.word", given receiver's own
// resolved declaration: a struct/union field first, then an interface
// member, then a modport. See memberLocation for why receiver is resolved
// once by the caller.
func (s *Server) memberHover(recv *sv.Declaration, word string) (*protocol.Hover, bool) {
	if hover, ok := s.structFieldHover(recv, word); ok {
		return hover, true
	}
	if hover, ok := s.interfaceMemberHover(recv, word); ok {
		return hover, true
	}
	return s.modportHover(recv, word)
}

// structFieldHover takes receiver's resolved declaration (receiver being
// the identifier immediately before a "." that itself immediately precedes
// word, see sv.DotReceiverAt) and, if its declared type is a struct/union
// typedef with a field named word, renders hover text for that field
// specifically. ok is false whenever this doesn't apply (receiver isn't
// struct/union-typed, or has no field named word) -- the caller then
// falls back to HoverInfo's plain scope-chain lookup for word, same as
// before this existed. That fallback matters: field-access reference
// resolution isn't modelled here (see scan.go's *ast.Typedef comment), so
// without this check word would always resolve that way, which can
// silently land on an unrelated declaration that merely happens to share
// the field's name (the same "coincidence" struct-member completion had
// before sv.Index.StructFields, reused here).
func (s *Server) structFieldHover(recv *sv.Declaration, word string) (*protocol.Hover, bool) {
	if recv.TypeName == "" {
		return nil, false
	}
	fields, ok := s.index.StructFields(recv.TypeName)
	if !ok {
		return nil, false
	}
	for _, f := range fields {
		if f.Name == word {
			return &protocol.Hover{
				Contents: protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: fieldHoverText(f)},
			}, true
		}
	}
	return nil, false
}

// interfaceMemberHover resolves receiver.word to one of receiver's own
// interface's member declarations (e.g. an interface-typed port's signal),
// mirroring structFieldHover -- gated on the same recv.TypeName != "" check,
// since receiver here is a typed instance, not the interface type itself
// (see modportHover for that case). Tried only after structFieldHover
// already failed: recv.TypeName might name either a struct/union typedef or
// an interface, and StructFields already reports "not found" cleanly for
// the latter.
func (s *Server) interfaceMemberHover(recv *sv.Declaration, word string) (*protocol.Hover, bool) {
	if recv.TypeName == "" {
		return nil, false
	}
	decl, ok := s.index.InterfaceMemberInfo(recv.TypeName, word)
	if !ok {
		return nil, false
	}
	return &protocol.Hover{
		Contents: protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: s.hoverContents(decl)},
	}, true
}

// modportHover resolves receiver.word to a modport declaration inside
// receiver's own interface, mirroring structFieldHover -- except gated on
// recv.Kind == KindInterface rather than recv.TypeName != "", since an
// interface name IS a type (it has none of its own to point at).
func (s *Server) modportHover(recv *sv.Declaration, word string) (*protocol.Hover, bool) {
	if recv.Kind != sv.KindInterface {
		return nil, false
	}
	decl, ok := s.index.ModportInfo(recv.Name, word)
	if !ok {
		return nil, false
	}
	return &protocol.Hover{
		Contents: protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: s.hoverContents(decl)},
	}, true
}

// fieldHoverText renders a single struct/union field the same way a port
// entry renders (portEntry reused verbatim -- a field and a port share
// the identical name+type-detail shape, see sv.Declaration.Fields).
func fieldHoverText(f sv.Port) string {
	return "```systemverilog\n" + portEntry(f) + "\n```"
}

// hoverContents renders d the same way hoverText always has, then, if d's
// own declared type (TypeName, Kind == KindPort, KindVariable or
// KindArgument only)
// itself resolves to a typedef, appends that typedef's own hover
// rendering as a second fenced block -- e.g. hovering a struct-typed
// variable shows both "pkg_types::bus_t link" AND the struct's expanded
// field list, the same expansion hovering "bus_t" directly already
// produces via typedefText, rather than requiring a second hover request
// on the type name itself to see what it contains.
func (s *Server) hoverContents(d sv.Declaration) string {
	value := hoverText(d)
	if d.TypeName == "" {
		return value
	}
	td, ok := s.index.Typedef(d.TypeName)
	if !ok {
		return value
	}
	return value + "\n\n" + hoverText(td)
}

func hoverText(d sv.Declaration) string {
	var b strings.Builder
	b.WriteString("```systemverilog\n")
	switch d.Kind {
	case sv.KindModule, sv.KindInterface, sv.KindProgram:
		fmt.Fprintf(&b, "%s %s%s", d.Kind, d.Name, portList(d.Ports()))
	case sv.KindFunction, sv.KindTask:
		if d.Prototype {
			b.WriteString("extern ")
		}
		b.WriteString(subprogramSignature(d))
	case sv.KindPort, sv.KindVariable, sv.KindArgument:
		b.WriteString(portEntry(sv.Port{Name: d.Name, Detail: d.Detail}))
	case sv.KindParameter:
		fmt.Fprintf(&b, "parameter %s", parameterText(d))
	case sv.KindModport:
		fmt.Fprintf(&b, "modport %s (%s)", d.Name, d.Detail)
	case sv.KindTypedef:
		b.WriteString(typedefText(d))
	case sv.KindEnumMember:
		switch {
		case d.Value() != "" && d.EnumTypedef() != "":
			fmt.Fprintf(&b, "%s = %s  // %s", d.Name, d.Value(), d.EnumTypedef())
		case d.Value() != "":
			fmt.Fprintf(&b, "%s = %s", d.Name, d.Value())
		case d.EnumTypedef() != "":
			fmt.Fprintf(&b, "enum member %s  // %s", d.Name, d.EnumTypedef())
		default:
			fmt.Fprintf(&b, "enum member %s", d.Name)
		}
	default:
		fmt.Fprintf(&b, "%s %s", d.Kind, d.Name)
	}
	b.WriteString("\n```")
	return b.String()
}

// portEntry renders one port/arg as "detail name" (e.g. "input logic
// clk"), falling back to a bare name when there's no direction/type
// detail at all.
func portEntry(p sv.Port) string {
	if p.Detail == "" {
		return p.Name
	}
	return p.Detail + " " + p.Name
}

// parameterText renders "[type] name [= default]" in real SV declaration
// order -- unlike portEntry's "detail name" prefix shape, since a
// parameter's default comes after its name, not before it like a port's
// direction/type.
func parameterText(d sv.Declaration) string {
	var b strings.Builder
	if d.Detail != "" {
		b.WriteString(d.Detail)
		b.WriteString(" ")
	}
	b.WriteString(d.Name)
	if d.Default() != "" {
		b.WriteString(" = ")
		b.WriteString(d.Default())
	}
	return b.String()
}

const maxHoverPorts = 10

// commaList renders items as one per line between open/close brackets,
// comma-separated with no trailing comma on the last shown line (real SV
// list syntax -- a port list and an enum's members both work this way) --
// real modules/enums can have many entries, and a single joined line (as
// function/task args use, see argSummary) gets unreadable fast. Capped
// at maxHoverPorts with a trailing "..." line, since hover text has no
// scroll affordance in most clients.
func commaList(open, close string, items []string) string {
	if len(items) == 0 {
		return open + close
	}
	shown := items
	truncated := len(items) > maxHoverPorts
	if truncated {
		shown = items[:maxHoverPorts]
	}
	lines := make([]string, len(shown))
	for i, it := range shown {
		lines[i] = "  " + it
	}
	body := strings.Join(lines, ",\n")
	if truncated {
		body += ",\n  ..."
	}
	return open + "\n" + body + "\n" + close
}

// portList renders a module/interface/program's port list.
func portList(ports []sv.Port) string {
	items := make([]string, len(ports))
	for i, p := range ports {
		items[i] = portEntry(p)
	}
	return commaList("(", ")", items)
}

// enumBody renders an enum typedef's members (already rendered as "NAME"
// or "NAME = value" by sv.Declaration.EnumMembers).
func enumBody(members []string) string {
	return commaList("{", "}", members)
}

// structBody renders a struct/union typedef's fields as one per line,
// each terminated with ";" -- unlike commaList's comma-separated lists,
// every SV struct/union member ends with its own ";", including the
// last one, so this can't reuse commaList directly.
func structBody(fields []sv.Port) string {
	if len(fields) == 0 {
		return "{}"
	}
	shown := fields
	truncated := len(fields) > maxHoverPorts
	if truncated {
		shown = fields[:maxHoverPorts]
	}
	var b strings.Builder
	b.WriteString("{\n")
	for _, f := range shown {
		fmt.Fprintf(&b, "  %s;\n", portEntry(f))
	}
	if truncated {
		b.WriteString("  ...\n")
	}
	b.WriteString("}")
	return b.String()
}

// typedefText renders a typedef's underlying content, dispatched on
// TypedefKind (see sv.Declaration's doc comments) -- "" (a forward
// declaration, e.g. "typedef class Foo;") falls back to the bare name,
// same as any other Kind with nothing further to show.
func typedefText(d sv.Declaration) string {
	switch d.TypedefKind() {
	case sv.TypedefAlias:
		return fmt.Sprintf("typedef %s %s", d.AliasType(), d.Name)
	case sv.TypedefEnum:
		prefix := "enum"
		if d.BaseType() != "" {
			prefix += " " + d.BaseType()
		}
		return fmt.Sprintf("typedef %s %s %s", prefix, enumBody(d.EnumMembers()), d.Name)
	case sv.TypedefStruct, sv.TypedefUnion:
		prefix := string(d.TypedefKind())
		if d.Packed() {
			prefix += " packed"
		}
		return fmt.Sprintf("typedef %s %s %s", prefix, structBody(d.Fields()), d.Name)
	default:
		return fmt.Sprintf("typedef %s", d.Name)
	}
}

// subprogramSignature renders a function/task declaration's header as
// "function <ret> name(<args>)" (no return type for a task or an implicit
// one).
func subprogramSignature(d sv.Declaration) string {
	if d.ReturnType() != "" {
		return fmt.Sprintf("%s %s %s(%s)", d.Kind, d.ReturnType(), d.Name, argSummary(d.Args()))
	}
	return fmt.Sprintf("%s %s(%s)", d.Kind, d.Name, argSummary(d.Args()))
}

// argSummary renders a function/task's argument list as "detail name,
// detail name, ..." (e.g. "int a, int b"), falling back to a bare name
// for an argument with no direction/type detail at all.
func argSummary(args []sv.Port) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = portEntry(a)
	}
	return strings.Join(parts, ", ")
}

// TextDocumentDocumentHighlight highlights every occurrence of the
// identifier under the cursor within the current file. It always uses the
// lexical scope-aware resolution of the references fallback (see
// scopedOccurrences), never the semantic model, and
// then additionally filters to this file, since a highlight is a
// within-document visual aid even when the symbol itself is referenceable
// workspace-wide (e.g. a module name).
func (s *Server) TextDocumentDocumentHighlight(_ *glsp.Context, params *protocol.DocumentHighlightParams) ([]protocol.DocumentHighlight, error) {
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
		// A keyword never resolves to a declaration and can't be a
		// connection or field name, so there is nothing to highlight --
		// answered before lexing, which is most of this request's cost.
		return []protocol.DocumentHighlight{}, nil
	}
	qualifier, hasQualifier := sv.QualifierAt(text, line, start)

	locs := s.fileOccurrences(s.tokensFor(params.TextDocument.URI, text), text, params.TextDocument.URI, line, character, start, word, qualifier, hasQualifier)
	out := make([]protocol.DocumentHighlight, 0, len(locs))
	for _, loc := range locs {
		out = append(out, protocol.DocumentHighlight{Range: loc.Range})
	}
	return out, nil
}

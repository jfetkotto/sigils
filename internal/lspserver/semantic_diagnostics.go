package lspserver

import (
	"fmt"
	"time"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/svparse/v2/ast"
	"github.com/jfetkotto/svparse/v2/diag"
	"github.com/jfetkotto/svparse/v2/lint"

	"github.com/jfetkotto/sigils/internal/semantic"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// defaultSemanticDebounce is how long the index must be quiet before the
// semantic checks are rerun, so a burst of keystrokes costs one run. The
// syntax errors stay immediate.
const defaultSemanticDebounce = 200 * time.Millisecond

// defaultScopedAfter is how slow a full semantic pass must have been for the
// next ones to be scoped to the changed files. A workspace whose full pass is
// faster than this just reruns it: scoping buys nothing there.
const defaultScopedAfter = 300 * time.Millisecond

// bootstrapFiles is how many files must have changed at once, as they do when
// a workspace is read (or a header many files include is saved, or a checkout
// the watcher sees), for the semantic pass to answer for the open documents
// before it does the whole workspace, with no pass scoped to every changed
// file: that would check most of the workspace, and the full pass again.
const bootstrapFiles = 200

// openDocuments returns the open documents that are indexed files.
func (s *Server) openDocuments() map[string]bool {
	out := map[string]bool{}
	for _, uri := range s.docs.URIs() {
		if isFileURI(string(uri)) {
			out[string(uri)] = true
		}
	}
	return out
}

// defaultSemanticFullDelay is how long after the last edit the full pass comes
// back, to refresh the files a scoped pass leaves alone (a change to a module
// can alter what is wrong in the places that instantiate it). It exists for
// typing, so that a burst of keystrokes costs one full pass: the full pass that
// follows a pass for the open documents after many files changed at once runs
// straight away, since a reading is not an edit.
const defaultSemanticFullDelay = 2 * time.Second

// semanticNotice is how long a semantic pass runs before the client is told
// that it is still running, so that a user who sees no diagnostics yet knows
// why. Long enough that most workspaces never see it.
const semanticNotice = 10 * time.Second

// setPassLimit gives the semantic service the workspace's time limit, and
// the notice to send when a pass is slow. A limit that does not parse is
// reported and replaced by the default.
func (s *Server) setPassLimit(cfg workspace.Config) {
	limit, err := cfg.SemanticTimeLimitValue()
	source := "the default limit"
	switch {
	case err != nil:
		s.log.Warningf("ignoring semanticTimeLimit in %s: %s; using %s", workspace.ConfigFileName, err, workspace.DefaultSemanticTimeLimit)
		source = fmt.Sprintf("the default limit, as semanticTimeLimit in %s is not a duration", workspace.ConfigFileName)
	case cfg.SemanticTimeLimit != nil:
		source = fmt.Sprintf("semanticTimeLimit in %s", workspace.ConfigFileName)
	}
	s.mu.Lock()
	s.semGaveUpShown, s.semGaveUpLogged = false, nil // a new session shows it again
	s.semLimit, s.semLimitSource = limit, source
	s.mu.Unlock()
	s.sem.SetPassLimits(semantic.PassLimits{Notice: semanticNotice, Slow: s.slowPass, Abandon: limit})
}

// slowPass tells the client, once for a pass, that the semantic pass is
// still running. It is window/logMessage, not progress: reporting progress
// the server starts needs window/workDoneProgress/create, a request whose
// reply must arrive before the first $/progress (LSP 3.17), and the pass
// would wait on the connection's reader, which the dispatcher holds while a
// message is handled alone.
func (s *Server) slowPass(elapsed time.Duration) {
	msg := fmt.Sprintf("the semantic diagnostics have been running for %s; the ones already shown stay until they finish", elapsed.Round(time.Second))
	s.log.Info(msg)
	if notify := s.getNotify(); notify != nil {
		notify(protocol.ServerWindowLogMessage, &protocol.LogMessageParams{Type: protocol.MessageTypeInfo, Message: "sigils: " + msg})
	}
}

// A failure may leave timers waiting from earlier edits. Stop those as
// well as suppressing retries, without interfering with a newer generation.
func (s *Server) gaveUp() bool {
	s.mu.Lock()
	failure := s.sem.Abandonment(s.index.ASTGeneration())
	if failure == nil {
		s.mu.Unlock()
		return false
	}
	if s.semTimer != nil {
		s.semTimer.Stop()
	}
	if s.semFullTimer != nil {
		s.semFullTimer.Stop()
	}
	s.semFullPending, s.semForceFull = false, false
	if s.semGaveUpLogged == failure {
		s.mu.Unlock()
		return true
	}
	s.semGaveUpLogged = failure
	show := !failure.Panicked() && !s.semGaveUpShown
	if show {
		s.semGaveUpShown = true
	}
	limit, source := s.semLimit, s.semLimitSource
	s.mu.Unlock()
	msg := "the semantic diagnostics stopped after an internal panic. The diagnostics already shown are kept and the checks run again when the workspace or settings change."
	if !failure.Panicked() {
		msg = fmt.Sprintf("the semantic diagnostics were given up after running for longer than %s (%s). "+
			"The diagnostics already shown are kept, and the checks run again after the next edit, change on disk to a file that is not open, or reading of the workspace. "+
			"To allow longer, set semanticTimeLimit in %s (for example \"semanticTimeLimit: 2m\"), or 0 for no limit, and restart the language server, which reads the setting when it starts",
			limit, source, workspace.ConfigFileName)
	}
	s.log.Warning(msg)
	if notify := s.getNotify(); notify != nil {
		notify(protocol.ServerWindowLogMessage, &protocol.LogMessageParams{Type: protocol.MessageTypeWarning, Message: "sigils: " + msg})
		if show {
			notify(protocol.ServerWindowShowMessage, &protocol.ShowMessageParams{Type: protocol.MessageTypeWarning, Message: "sigils: " + msg})
		}
	}
	return true
}

// scheduleSemantic arranges for the semantic diagnostics to be recomputed
// once the index has been quiet for semanticDebounce. It is a no-op before
// Initialize (no client to publish to), when the workspace turned semantic
// diagnostics off in .sigils.yaml, and while the workspace is being read
// (endIndexing schedules the pass then).
func (s *Server) scheduleSemantic() {
	s.sem.Edited()
	if s.getNotify() == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdownReceived || !s.cfg.SemanticDiagnosticsEnabled() || s.indexing > 0 || s.sem.Abandoned(s.index.ASTGeneration()) {
		return
	}
	if s.semFullPending && s.semFullTimer != nil {
		s.semFullTimer.Reset(s.semFullDelay) // the full pass waits for the edits to stop
	}
	if s.semTimer == nil {
		s.semTimer = time.AfterFunc(s.semanticDebounce, s.refreshSemantic)
		return
	}
	s.semTimer.Reset(s.semanticDebounce)
}

// armFullPass makes the full pass run semFullDelay from now (or later, if more
// edits come).
func (s *Server) armFullPass() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdownReceived || s.sem.Abandoned(s.index.ASTGeneration()) {
		return
	}
	s.semFullPending = true
	if s.semFullTimer == nil {
		s.semFullTimer = time.AfterFunc(s.semFullDelay, func() {
			s.mu.Lock()
			if !s.semFullPending {
				s.mu.Unlock()
				return
			}
			s.semForceFull, s.semFullPending = true, false
			s.mu.Unlock()
			s.refreshSemantic()
		})
		return
	}
	s.semFullTimer.Reset(s.semFullDelay)
}

// refreshSemantic recomputes the semantic diagnostics and publishes every
// file whose list changed, including files that just became clean.
//
// On a workspace big enough that the whole pass takes a noticeable time, only
// the files changed since the last pass are analysed (a few tens of
// milliseconds each, plus elaboration, against seconds), and the full pass is
// armed to follow once the edits stop. Otherwise it is the full pass.
func (s *Server) refreshSemantic() {
	s.mu.Lock()
	// A timer may have fired just before Shutdown or gaveUp stopped it.
	if s.shutdownReceived || s.sem.Abandoned(s.index.ASTGeneration()) {
		s.mu.Unlock()
		return
	}
	if s.indexing > 0 {
		// A timer armed before the workspace began to be read. What changed,
		// and whether a full pass is wanted, are kept for the pass that
		// endIndexing schedules.
		s.mu.Unlock()
		return
	}
	if done := s.semanticDone; done != nil {
		defer done()
	}
	dirty := s.semDirty
	s.semDirty = make(map[string]bool)
	scoped := !s.semForceFull && s.semHaveFull && len(dirty) > 0 && s.semLastFull > s.semScopedAfter
	// When many files changed at once (see bootstrapFiles) on the first pass, or
	// on a pass that would be scoped anyway, the open documents are answered
	// first and the full pass follows at once on this goroutine, reusing the
	// design the first part elaborated. With no open document no one is
	// waiting, so the full pass alone runs.
	openFirst := false
	if (scoped || (!s.semHaveFull && !s.semForceFull)) && len(dirty) > bootstrapFiles {
		if open := s.openDocuments(); len(open) > 0 {
			dirty, scoped, openFirst = open, true, true
			s.semHaveFull, s.semLastFull = true, max(s.semLastFull, s.semScopedAfter+1)
		} else {
			scoped = false
		}
	}
	s.semForceFull = false
	s.mu.Unlock()
	if !scoped {
		s.refreshFull(false)
	} else if s.refreshScoped(dirty, !openFirst) && openFirst {
		s.refreshFull(true)
	}
}

// refreshFull runs the full pass and publishes every file whose list changed.
// followUp is set for the full pass that follows the open documents' pass at
// once. An edit that interrupts that pass or a slow workspace's delayed full
// pass has scheduled its own check. Leave it free to answer the edited file
// first and bring the full pass back once typing stops. After a panic or
// timeout, the next change to the workspace schedules the pass.
func (s *Server) refreshFull(followUp bool) {
	byFile, gen, cost := s.sem.DiagnosticsWithCost()
	if byFile == nil && s.gaveUp() {
		return
	}
	fresh := make(map[string][]shownDiagnostic, len(byFile))
	for uri, ds := range byFile {
		fresh[uri] = semanticDiagnostics(ds)
	}

	// A reading may have started after the timer passed the gate, even
	// before the checker took its snapshot. Check again at commit time.
	s.mu.Lock()
	if byFile == nil || s.indexing > 0 || gen != s.index.ASTGeneration() {
		if followUp || (s.indexing == 0 && s.semHaveFull && s.semLastFull > s.semScopedAfter) {
			s.mu.Unlock()
			s.armFullPass()
			return
		}
		s.semForceFull = true
		s.mu.Unlock()
		s.scheduleSemantic()
		return
	}
	s.semLastFull, s.semHaveFull = cost, true
	if s.semFullPending && s.semFullTimer != nil {
		s.semFullTimer.Stop()
	}
	s.semFullPending = false
	old := s.semDiags
	s.semDiags = fresh
	var changed []string
	for uri, ds := range fresh {
		if !sameDiagnostics(old[uri], ds) {
			changed = append(changed, uri)
		}
	}
	for uri := range old {
		if _, still := fresh[uri]; !still {
			changed = append(changed, uri)
		}
	}
	s.mu.Unlock()
	s.publish(changed)
}

// refreshScoped analyses only the files in dirty and publishes those that
// changed, then, if arm is set, arms the full pass. It reports whether the
// pass completed; if not, dirty is kept for the pass it schedules, or, if it
// was given up after a panic or timeout, for the pass the next change schedules.
func (s *Server) refreshScoped(dirty map[string]bool, arm bool) bool {
	byFile, gen := s.sem.DiagnosticsFor(dirty)
	s.mu.Lock()
	if byFile == nil || s.indexing > 0 || gen != s.index.ASTGeneration() {
		for uri := range dirty {
			s.semDirty[uri] = true
		}
		s.mu.Unlock()
		if byFile == nil && s.gaveUp() {
			return false
		}
		s.scheduleSemantic()
		return false
	}
	var changed []string
	for uri := range dirty {
		ds := semanticDiagnostics(byFile[uri])
		if sameDiagnostics(s.semDiags[uri], ds) {
			continue
		}
		changed = append(changed, uri)
		if len(ds) == 0 {
			delete(s.semDiags, uri)
		} else {
			s.semDiags[uri] = ds
		}
	}
	s.mu.Unlock()
	s.publish(changed)
	if arm {
		s.armFullPass()
	}
	return true
}

// beginIndexing holds the semantic pass back while the workspace is read. The
// index then has some files and not others, so a pass over it would report
// modules and names as missing that are only not read yet, and its time would
// say nothing about the workspace (refreshSemantic chooses the kind of pass by
// it). Each call is paired with endIndexing.
func (s *Server) beginIndexing() {
	s.mu.Lock()
	s.indexing++
	s.mu.Unlock()
}

// endIndexing lets the semantic pass run again, and schedules it for what
// changed meanwhile.
func (s *Server) endIndexing() {
	s.mu.Lock()
	s.indexing--
	s.mu.Unlock()
	s.scheduleSemantic()
}

func semanticDiagnostics(ds []diag.Diagnostic) []shownDiagnostic {
	out := make([]shownDiagnostic, len(ds))
	for i, d := range ds {
		r := d.Range
		endLine, endChar := visibleEnd(r)
		out[i] = shownDiagnostic{
			Line: r.Line, Character: r.Character, EndLine: endLine, EndCharacter: endChar,
			Severity: lspSeverity(d.Severity), Code: d.Code, Message: d.Message, Clause: d.Clause,
		}
		for _, rel := range d.Related {
			if !isFileURI(rel.Range.File) {
				continue
			}
			el, ec := visibleEnd(rel.Range)
			out[i].Related = append(out[i].Related, shownRelated{
				URI: rel.Range.File, Line: rel.Range.Line, Character: rel.Range.Character,
				EndLine: el, EndCharacter: ec, Message: rel.Message,
			})
		}
	}
	return out
}

// visibleEnd is the end of r, or one character past its start if r is empty
// or backwards, so that the client has something to show.
func visibleEnd(r ast.Position) (int, int) {
	if r.EndLine < r.Line || (r.EndLine == r.Line && r.EndCharacter <= r.Character) {
		return r.Line, r.Character + 1
	}
	return r.EndLine, r.EndCharacter
}

func lspSeverity(s diag.Severity) protocol.DiagnosticSeverity {
	switch s {
	case diag.Error:
		return protocol.DiagnosticSeverityError
	case diag.Warning:
		return protocol.DiagnosticSeverityWarning
	case diag.Info:
		return protocol.DiagnosticSeverityInformation
	}
	return protocol.DiagnosticSeverityHint
}

// lintConfig turns the workspace's lint settings into svparse's, nil when lint
// is off. Settings that do not validate (a misspelt rule name) are reported
// and replaced by the defaults, rather than silently disabling nothing or
// everything.
func (s *Server) lintConfig(cfg workspace.Config) *lint.Config {
	if !cfg.LintEnabled() {
		return nil
	}
	out := lint.Config{}
	if cfg.Lint != nil {
		out = lint.Config{Rules: cfg.Lint.Rules, Ignore: cfg.Lint.Ignore}
	}
	if err := out.Validate(); err != nil {
		s.log.Warningf("ignoring the lint settings in %s: %s", workspace.ConfigFileName, err)
		out = lint.Config{}
	}
	return &out
}

// semanticNavigation reports whether the workspace turned semantic navigation
// on.
func (s *Server) semanticNavigation() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.SemanticNavigationEnabled()
}

// semanticDefinition answers go-to-definition from the semantic model, when
// that is turned on and the model resolves the name under the cursor.
func (s *Server) semanticDefinition(uri string, pos protocol.Position) ([]protocol.Location, bool) {
	if !s.semanticNavigation() {
		return nil, false
	}
	locs, ok := s.sem.Definition(uri, int(pos.Line), int(pos.Character))
	if !ok {
		return nil, false
	}
	return toProtocolLocations(locs), true
}

// semanticReferences answers find-references from the semantic model, when
// that is turned on and the model resolves the name under the cursor.
func (s *Server) semanticReferences(uri string, pos protocol.Position, includeDeclaration bool) ([]protocol.Location, bool) {
	if !s.semanticNavigation() {
		return nil, false
	}
	locs, ok := s.sem.References(uri, int(pos.Line), int(pos.Character), includeDeclaration)
	if !ok {
		return nil, false
	}
	return toProtocolLocations(locs), true
}

func toProtocolLocations(locs []semantic.Location) []protocol.Location {
	out := make([]protocol.Location, len(locs))
	for i, l := range locs {
		out[i] = protocol.Location{
			URI: l.URI,
			Range: protocol.Range{
				Start: position(l.Line, l.Character),
				End:   position(l.EndLine, l.EndCharacter),
			},
		}
	}
	return out
}

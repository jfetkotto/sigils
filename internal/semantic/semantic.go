// Package semantic is sigils' use of svparse's semantic model (sema), the
// elaborator (elab) and the lint rules. It answers "what does this mean?" for
// a position (the resolved type of the expression under the cursor and its
// constant value, beside what the declaration index already knows about the
// name), produces the semantic, elaboration and lint diagnostics, answers
// definition, references and rename (navigate.go), and classifies names for
// semantic tokens (tokens.go). Models are built lazily from the parse trees
// the index keeps, and rebuilt only when they change.
package semantic

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jfetkotto/svparse/v2/ast"
	"github.com/jfetkotto/svparse/v2/diag"
	"github.com/jfetkotto/svparse/v2/elab"
	"github.com/jfetkotto/svparse/v2/lint"
	"github.com/jfetkotto/svparse/v2/preprocessor"
	"github.com/jfetkotto/svparse/v2/sema"
)

// Snapshot is the workspace as the semantic model sees it: every file's parse
// tree, the comments that carry lint directives, and a generation number that
// changes whenever any of them does.
type Snapshot struct {
	Files      []*ast.File
	Directives []preprocessor.Comment
	Generation uint64
	// Included maps the path of each file another file includes to the files
	// that include it (see sv.Snapshot). They are left out of the model: their
	// text is part of the includer's tree, where it is checked against the
	// names in scope there (LRM 22.4).
	Included map[string][]string
}

// Source supplies the current Snapshot (see sv.Index.Snapshot).
type Source func() Snapshot

// Service builds the semantic model on demand and caches it per generation.
type Service struct {
	// One model for each state of the workspace serves everything at once, as
	// svparse's model may be read by several goroutines. view hands out that
	// state, a Service that never changes and that requests use without a lock;
	// checker does the diagnostics over it, one pass at a time.
	checker *Service
	front   *Service // of a checker: whose views it checks
	current *Service // the view for gen; guarded by mu
	frozen  bool     // this is a view
	navMu   sync.Mutex

	source Source
	// generation, if set, reads the generation Source's snapshot would have.
	generation func() uint64

	mu         sync.Mutex
	gen        uint64
	built      bool
	comp       *sema.Compilation
	model      *sema.Model
	files      map[string]*ast.File
	directives []preprocessor.Comment
	included   map[string][]string // see Snapshot.Included

	// cfgMu guards the settings, apart from mu so that changing them never
	// waits for a pass.
	cfgMu sync.Mutex
	// lint, if set, makes Diagnostics include the lint findings, and
	// checkAssignments makes elaboration type-check assignments. cfgGen counts
	// their changes and changes to the pass limits.
	lint             *lint.Config
	checkAssignments bool
	cfgGen           uint64
	seenCfg          uint64 // the cfgGen the cached results are for; guarded by mu

	// limits bound how long a pass runs (see SetPassLimits); guarded by cfgMu.
	limits PassLimits
	// passHook is for tests (see SetPassHook); guarded by cfgMu.
	passHook func(full bool)

	// abandoned prevents another attempt on the same inputs. Guarded by cfgMu.
	abandoned *Abandonment

	// runMu guards the pass now running, so Edited can cancel it.
	// stopped says none is wanted any more (see Stop).
	runMu      sync.Mutex
	cancelRun  context.CancelFunc
	runningGen uint64
	stopped    bool

	nav    *navIndex // see navigate.go
	navGen uint64

	diags    map[string][]diag.Diagnostic // by file, for generation diagsGen
	diagsGen uint64
	diagsOK  bool
	fullCost time.Duration // cost of computing diags, even on a cache hit

	// design is the elaboration for generation designGen, with its problems.
	design      *elab.Design
	designDiags []diag.Diagnostic
	designGen   uint64
	designCost  time.Duration // elaboration can be shared by scoped and full passes

	// elaborate is elab.Elaborate, held in a field so that a test can make
	// elaboration slow.
	elaborate func(context.Context, *sema.Compilation, elab.Options) (*elab.Design, []diag.Diagnostic)
}

// New returns a Service reading its trees from source.
func New(source Source) *Service {
	s := &Service{source: source, checker: &Service{elaborate: elab.Elaborate}}
	s.checker.front = s
	return s
}

// view is the workspace as it is now, built if it has changed.
func (s *Service) view() *Service {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fileLocked("")
	if s.current == nil || s.current.gen != s.gen {
		s.current = &Service{frozen: true, built: true, gen: s.gen, comp: s.comp, model: s.model,
			files: s.files, directives: s.directives, included: s.included}
	}
	return s.current
}

// SetGeneration gives the service a cheap way to read the generation of the
// workspace, so a request that finds the model current does not have to take a
// whole Snapshot to find that out.
func (s *Service) SetGeneration(gen func() uint64) { s.generation, s.checker.generation = gen, gen }

// Info is what the semantic model knows about a position. Each part may be
// absent: a keyword has none, a declaration's name has only Symbol, and an
// operator inside an expression has Expr and, if it is enclosed by another
// expression, Parent.
type Info struct {
	// Symbol describes the name under the cursor when it resolves to
	// something with a type or a value (a signal, a port, a parameter).
	Symbol *Entry
	// Expr describes the smallest expression under the cursor.
	Expr *Entry
	// Parent describes the expression that directly encloses Expr, when it is
	// a different, larger expression: hovering "a" in "a + b" gives the sum.
	Parent *Entry
}

// Entry is one thing described: source text, its type and, when it is a
// constant, its value.
type Entry struct {
	Text   string
	Kind   string // symbol kind, "" for an expression
	Type   string
	Bits   int // 0 when the type has no defined width
	Signed bool
	Value  string // "" when not a constant
	// ContextBits is the width the expression is evaluated at when it is
	// part of an assignment's right-hand side and the assignment widens it
	// beyond its own width (LRM 11.8.1); 0 when it is the same as Bits.
	ContextBits int
}

// Describe resolves the position (line and character are the zero-based LSP
// values, characters in UTF-16 units, as svparse positions are) in uri. word
// is the identifier under the cursor, "" if none.
func (s *Service) Describe(uri string, line, character int, word string) (info Info, ok bool) {
	defer func() {
		if recover() != nil { // hover must never take the server down
			info, ok = Info{}, false
		}
	}()
	s = s.view()
	file := s.files[uri]
	var at found
	if file != nil {
		at = s.locate(file, uri, line, character, false)
	} else {
		// An included file is part of its includers' trees: find the
		// position in the first one that has text there.
		for _, inc := range s.included[uri] {
			if f := s.files[inc]; f != nil {
				if at = s.locate(f, uri, line, character, true); at.hit {
					break
				}
			}
		}
	}
	if at.scope == nil || (file == nil && !at.hit) {
		return Info{}, false
	}
	// Inside an expression the expression answers for its names (a member
	// name looked up on its own would find an unrelated symbol). A name
	// outside any expression is a declaration's, resolved from the scope.
	if len(at.path) == 0 && word != "" {
		if e, found := s.symbol(at.scope, word); found {
			info.Symbol = e
		}
	}
	if n := len(at.path); n > 0 {
		ctx := s.assignmentContext(at)
		if e, found := s.expr(at.scope, at.path[n-1], ctx); found {
			info.Expr = e
		}
		for i := n - 2; i >= 0; i-- {
			if _, paren := at.path[i].(*ast.Paren); paren {
				continue
			}
			if e, found := s.expr(at.scope, at.path[i], ctx); found && (info.Expr == nil || e.Text != info.Expr.Text) {
				info.Parent = e
			}
			break
		}
	}
	return info, info.Symbol != nil || info.Expr != nil || info.Parent != nil
}

// assignmentContext binds the right-hand side of the assignment containing
// the position against its target's type, the way the language evaluates it
// (LRM 11.8.1: operands are widened to the larger of the sides), and indexes
// the result by source expression. It is nil outside an assignment.
func (s *Service) assignmentContext(at found) map[ast.Expr]sema.BoundExpr {
	if at.assign == nil || len(at.path) == 0 || at.assign.RHS != at.path[0] {
		return nil
	}
	lhs, _ := s.model.Query(at.scope, at.assign.LHS)
	if lhs.Type() == nil {
		return nil
	}
	rhs, _ := s.model.QueryAssign(at.scope, lhs.Type(), at.assign.RHS)
	if rhs == nil {
		return nil
	}
	byExpr := map[ast.Expr]sema.BoundExpr{}
	sema.WalkBound(rhs, func(b sema.BoundExpr) bool {
		if src := b.Source(); src != nil {
			if _, dup := byExpr[src]; !dup {
				byExpr[src] = b
			}
		}
		return true
	})
	return byExpr
}

// fileLocked returns uri's tree, rebuilding the model if the workspace
// changed since it was last built.
func (s *Service) fileLocked(uri string) *ast.File {
	if s.front != nil { // a checker takes the front's model, and keeps its own results
		if v := s.front.view(); !s.built || v.gen != s.gen {
			s.comp, s.model, s.files, s.gen, s.built = v.comp, v.model, v.files, v.gen, true
			s.directives, s.included, s.diagsOK = v.directives, v.included, false
		}
		return s.files[uri]
	}
	if s.built && s.generation != nil && s.generation() == s.gen {
		return s.files[uri]
	}
	snap := s.source()
	files, gen := snap.Files, snap.Generation
	if !s.built || gen != s.gen {
		// Continue the last compilation: the scopes of files that did not change
		// are kept, which is what lets elaboration keep its work.
		comp := sema.NewCompilationFrom(s.comp, sema.Options{})
		byURI := make(map[string]*ast.File, len(files))
		for _, f := range files {
			if len(snap.Included[f.Path]) > 0 {
				continue
			}
			comp.AddFile(f)
			byURI[f.Path] = f
		}
		s.comp, s.model, s.files, s.gen, s.built = comp, comp.Model(), byURI, gen, true
		s.directives, s.included = snap.Directives, snap.Included
		s.diagsOK = false
	}
	return s.files[uri]
}

// symbol describes a name looked up from scope.
func (s *Service) symbol(scope *sema.Scope, name string) (*Entry, bool) {
	sym := scope.Lookup(name).Symbol
	if sym == nil {
		return nil, false
	}
	e := &Entry{Text: name, Kind: sym.Kind.String()}
	defer func() {
		if e.Type == invalidType {
			e.Type, e.Bits = "", 0
		}
	}()
	switch sym.Kind {
	case sema.SymVariable, sema.SymNet, sema.SymPort, sema.SymArg, sema.SymParameter, sema.SymLoopVar, sema.SymGenvar:
		if t, _ := s.model.TypeOf(sym); t != nil {
			fillType(e, t)
		}
	}
	if sym.Kind == sema.SymParameter {
		if c, ds := s.model.ParamValue(sym, nil); len(ds) == 0 {
			e.Value = valueString(c)
		}
	}
	return e, e.Type != "" || e.Value != ""
}

// expr describes an expression bound in scope.
func (s *Service) expr(scope *sema.Scope, x ast.Expr, ctx map[ast.Expr]sema.BoundExpr) (*Entry, bool) {
	be, _ := s.model.Query(scope, x)
	if be.Type() == nil || be.Type().String() == invalidType {
		return nil, false
	}
	e := &Entry{Text: ast.ExprString(x)}
	fillType(e, be.Type())
	if e.Type == "" {
		return nil, false
	}
	if c, ds := s.model.EvalBound(be, nil); len(ds) == 0 {
		e.Value = valueString(c)
	}
	if b, ok := ctx[x]; ok && b.Type() != nil {
		if w, ok := sema.Bits(b.Type()); ok && w != e.Bits {
			e.ContextBits = w
		}
	}
	return e, true
}

// valueString shows an integer constant in decimal, which is how it reads in
// a hover, and anything else (reals, strings, x/z values) as sema prints it.
func valueString(c sema.Const) string {
	if c.Kind == sema.ConstInt {
		if v, ok := c.Int64(); ok {
			return strconv.FormatInt(v, 10)
		}
	}
	return c.String()
}

// invalidType is how sema prints the type of an expression it could not
// resolve; it says nothing a reader wants.
const invalidType = "<invalid>"

func fillType(e *Entry, t sema.Type) {
	e.Type = t.String()
	if w, ok := sema.Bits(t); ok {
		e.Bits = w
	}
	e.Signed = sema.IsIntegral(t) && sema.IsSigned(t)
}

// Markdown renders i as the hover section that follows the declaration: one
// line per entry, "`text` : `type` (width, sign) = value".
func (i Info) Markdown() string {
	var lines []string
	add := func(label string, e *Entry) {
		if e != nil {
			lines = append(lines, label+e.line())
		}
	}
	add("", i.Symbol)
	add("", i.Expr)
	add("in ", i.Parent)
	return strings.Join(lines, "  \n")
}

func (e *Entry) line() string {
	var b strings.Builder
	fmt.Fprintf(&b, "`%s`", e.Text)
	if e.Kind != "" {
		fmt.Fprintf(&b, " (%s)", e.Kind)
	}
	if e.Type != "" {
		fmt.Fprintf(&b, " : `%s`", e.Type)
		var facts []string
		if e.Bits > 0 {
			facts = append(facts, fmt.Sprintf("%d bit", e.Bits))
			if e.Bits != 1 {
				facts[0] += "s"
			}
			if e.Signed {
				facts = append(facts, "signed")
			}
			if e.ContextBits > 0 {
				facts = append(facts, fmt.Sprintf("%d in this assignment", e.ContextBits))
			}
		}
		if len(facts) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(facts, ", "))
		}
	}
	if e.Value != "" {
		fmt.Fprintf(&b, " = `%s`", e.Value)
	}
	return b.String()
}

// found is where a position lies: the scope to resolve names in and the
// chain of expressions containing it, outermost first.
type found struct {
	scope  *sema.Scope
	path   []ast.Expr
	assign *ast.Assign // the innermost assignment around the position
	hit    bool        // a node of the file itself holds the position
}

// locate finds the innermost scope and the expression chain at a position by
// walking the tree down every node that contains it. Children are visited
// after their parent, so the last node recorded is the deepest.
func (s *Service) locate(f *ast.File, uri string, line, character int, through bool) found {
	us, _ := s.model.UnitScope(f.Path)
	res := &found{scope: us}
	ast.Walk(&locator{model: s.model, uri: uri, line: line, char: character, res: res, scope: us, through: through}, f)
	return *res
}

type locator struct {
	model      *sema.Model
	uri        string
	line, char int
	res        *found

	scope  *sema.Scope
	path   []ast.Expr
	assign *ast.Assign

	// through makes the walk pass over nodes written in other files, as when
	// uri is included in the tree being walked: only nodes in uri are matched.
	through bool
}

func (w *locator) contains(p ast.Position) bool {
	if p.File != "" && p.File != w.uri {
		return false
	}
	afterStart := w.line > p.Line || (w.line == p.Line && w.char >= p.Character)
	beforeEnd := w.line < p.EndLine || (w.line == p.EndLine && w.char < p.EndCharacter)
	return afterStart && beforeEnd
}

func (w *locator) Visit(n ast.Node) ast.Visitor {
	if n == nil {
		return nil
	}
	if _, isFile := n.(*ast.File); isFile {
		return w
	}
	if p := n.Pos(); w.through && p.File != w.uri {
		// Another file's text: its scope still encloses what follows, but it
		// can't hold the position.
		next := *w
		if sc, ok := w.model.ScopeOf(n); ok {
			next.scope = sc
		}
		return &next
	}
	if !w.contains(n.Pos()) {
		return nil
	}
	next := *w
	if sc, ok := w.model.ScopeOf(n); ok {
		next.scope = sc
	}
	if e, ok := n.(ast.Expr); ok {
		next.path = append(append([]ast.Expr(nil), w.path...), e)
	}
	if a, ok := n.(*ast.Assign); ok {
		next.assign = a
	}
	*w.res = found{scope: next.scope, path: next.path, assign: next.assign, hit: true}
	return &next
}

// Diagnostics returns the semantic problems of the whole workspace, grouped
// by the file each is in: duplicate definitions, unresolved names and types,
// illegal assignments and drivers, and the like (everything sema reports
// beyond syntax, which the index already has). The result is for the
// generation of the trees seen at the call, which is also returned; callers
// compare it with the index's to tell whether the answer went stale while
// it was being computed.
func (s *Service) Diagnostics() (map[string][]diag.Diagnostic, uint64) {
	byFile, gen, _ := s.DiagnosticsWithCost()
	return byFile, gen
}

// DiagnosticsWithCost also reports how long the full checks and elaboration
// took, so the scheduler can judge the cost of the next edit even when a
// scoped pass already elaborated the design or the full result was cached.
func (s *Service) DiagnosticsWithCost() (map[string][]diag.Diagnostic, uint64, time.Duration) {
	return s.checker.diagnostics(nil)
}

// Recover under the checker lock so no retry can start before the failure
// is recorded. Building the view can itself panic, before s.gen is updated.
func (s *Service) diagnostics(files map[string]bool) (map[string][]diag.Diagnostic, uint64, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.settingsLocked()
	gen := s.gen
	defer func() {
		if recover() != nil {
			s.design, s.designDiags, s.diags, s.diagsOK = nil, nil, nil, false
			s.noteGivenUp(gen, s.seenCfg, true)
		}
	}()
	if s.generation != nil {
		gen = s.generation()
		if s.givenUp(gen, s.seenCfg) {
			return nil, 0, 0
		}
	}
	s.fileLocked("")
	gen = s.gen
	if files == nil && s.diagsOK {
		return s.diags, s.diagsGen, s.fullCost
	}
	byFile, ok := s.computeLocked(cfg, files)
	if !ok {
		return nil, 0, 0
	}
	if files == nil {
		s.diags, s.diagsGen, s.diagsOK = byFile, gen, true
		return byFile, gen, s.fullCost
	}
	for f := range files {
		if _, ok := byFile[f]; !ok {
			byFile[f] = nil
		}
	}
	return byFile, gen, 0
}

type settings struct {
	lint             *lint.Config
	checkAssignments bool
}

// settingsLocked reads the settings, discarding what was computed under others.
func (s *Service) settingsLocked() settings {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.seenCfg != s.cfgGen {
		s.seenCfg, s.design, s.diagsOK = s.cfgGen, nil, false
	}
	return settings{s.lint, s.checkAssignments}
}

// Edited tells the service the workspace may have changed. A pass over what it
// was before is cancelled: its answer would be thrown away.
func (s *Service) Edited() { s.checker.cancelStale() }

func (s *Service) cancelStale() {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.cancelRun != nil && (s.stopped || s.generation != nil && s.generation() != s.runningGen) {
		s.cancelRun()
	}
}

// Stop ends the pass now running, if any, and every one started later, as an
// edit would: the server is shutting down and nobody will read the answer. It
// does not wait for the pass, so the reply to the shutdown is not delayed.
// Requests are still answered.
func (s *Service) Stop() {
	s = s.checker
	s.runMu.Lock()
	s.stopped = true
	s.runMu.Unlock()
	s.cancelStale()
}

// PassLimits bound how long a diagnostics pass runs. The limit only ends a
// pass, which then keeps and publishes nothing, as when an edit ends it: no
// limit decides what is published, so a file never shows part of its findings
// because a pass was slow.
type PassLimits struct {
	// Notice is how long a pass runs before Slow is called, once, on a
	// goroutine of its own, so that the user learns why nothing is shown yet.
	// Zero calls nothing.
	Notice time.Duration
	Slow   func(elapsed time.Duration)
	// Abandon is how long a pass runs before it is given up. Zero is no limit.
	// A pass given up is not run again until the workspace or the settings
	// change (see Abandoned): it would only take as long again.
	Abandon time.Duration
}

// SetPassLimits sets the limits of the passes that start after it. A pass
// already given up may run again, since the new limit may let it finish.
func (s *Service) SetPassLimits(l PassLimits) {
	s = s.checker
	s.cfgMu.Lock()
	s.limits = l
	s.cfgGen++
	s.cfgMu.Unlock()
}

// errTooLong is the cause of a pass's context when it ran past the limit.
var errTooLong = errors.New("the pass ran past its time limit")

// Abandonment identifies a failed pass so the server can report it once,
// even if several timers observe the same failure.
type Abandonment struct {
	gen, cfg uint64
	panicked bool
}

// Panicked distinguishes an internal error from exceeding the time limit.
func (a *Abandonment) Panicked() bool { return a.panicked }

// Abandoned reports whether another attempt would repeat a failure.
func (s *Service) Abandoned(gen uint64) bool { return s.Abandonment(gen) != nil }

// Abandonment returns the failure for gen under the current settings, if any.
func (s *Service) Abandonment(gen uint64) *Abandonment {
	s = s.checker
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if a := s.abandoned; a != nil && a.gen == gen && a.cfg == s.cfgGen {
		return a
	}
	return nil
}

// running is a context for a pass over generation gen, cancelled by Edited and
// Stop, and by the limit with errTooLong as its cause.
func (s *Service) running(gen uint64) (context.Context, func()) {
	s.cfgMu.Lock()
	l := s.limits
	s.cfgMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	run, stop := ctx, context.CancelFunc(func() {})
	if l.Abandon > 0 {
		run, stop = context.WithTimeoutCause(ctx, l.Abandon, errTooLong)
	}
	s.runMu.Lock()
	s.cancelRun, s.runningGen = cancel, gen
	s.runMu.Unlock()
	s.cancelStale() // it may have changed before there was anything to cancel
	var notice *time.Timer
	if l.Notice > 0 && l.Slow != nil {
		start := time.Now()
		notice = time.AfterFunc(l.Notice, func() {
			if run.Err() == nil {
				l.Slow(time.Since(start))
			}
		})
	}
	return run, func() {
		if notice != nil {
			notice.Stop()
		}
		s.runMu.Lock()
		s.cancelRun = nil
		s.runMu.Unlock()
		stop()
		cancel()
	}
}

// givenUp uses the settings captured by the checker before the pass.
func (s *Service) givenUp(gen, cfg uint64) bool {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	a := s.abandoned
	return a != nil && a.gen == gen && a.cfg == cfg
}

func (s *Service) noteGivenUp(gen, cfg uint64, panicked bool) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.abandoned = &Abandonment{gen: gen, cfg: cfg, panicked: panicked}
}

// DiagnosticsFor is Diagnostics limited to the files in files: the problems in
// those files only, with an (empty) entry for each so a caller can tell a file
// that became clean. It does the work for those files alone, apart from
// elaborating the design (which it keeps for the generation, so a later full
// pass does not repeat it): a change to one file of a large workspace is
// answered in a fraction of the time of the whole workspace. A change can
// alter problems in other files too (a port renamed breaks its instances);
// those are found by the next Diagnostics.
func (s *Service) DiagnosticsFor(files map[string]bool) (byFile map[string][]diag.Diagnostic, gen uint64) {
	byFile, gen, _ = s.checker.diagnostics(files)
	return byFile, gen
}

// SetPassHook has hook called by each of this service's passes once Edited can
// cancel it, with whether it is the full pass; nil calls nothing. It exists for
// tests, which use it to make an edit land while a pass runs. It belongs to one
// service so that a test never meets the passes of another test's server.
func (s *Service) SetPassHook(hook func(full bool)) {
	s = s.checker
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.passHook = hook
}

// computeLocked runs the checks over files (all, if nil) and groups what they
// find by file. ok is false if an edit cancelled it, or it ran past the limit
// (now or before, for this generation and settings).
func (s *Service) computeLocked(cfg settings, files map[string]bool) (_ map[string][]diag.Diagnostic, ok bool) {
	if s.givenUp(s.gen, s.seenCfg) {
		return nil, false // see Abandoned
	}
	start := time.Now()
	run, done := s.running(s.gen)
	defer done()
	// Record a timeout only when it stopped the pass. A panic after the
	// deadline must still be reported as a panic, exactly once.
	cancelled := func() bool {
		if run.Err() == nil {
			return false
		}
		if errors.Is(context.Cause(run), errTooLong) {
			s.noteGivenUp(s.gen, s.seenCfg, false)
		}
		return true
	}
	s.cfgMu.Lock()
	hook := s.passHook
	s.cfgMu.Unlock()
	if hook != nil {
		hook(files == nil)
	}
	var set diag.Set
	want := func(ds []diag.Diagnostic) {
		for _, d := range ds {
			if files == nil || files[d.Range.File] {
				set.Add(d)
			}
		}
	}
	want(s.comp.Diagnostics())
	want(s.model.Diagnostics())
	set.AddAll(s.model.CheckStatementsIn(files))
	if cancelled() {
		return nil, false
	}
	set.AddAll(s.model.CheckNamesIn(files))
	// Elaboration finds what only the instance tree shows: modules that are not
	// defined, port and parameter mismatches. Nothing stops it part way to
	// report what it has: that would make what a file shows depend on how fast
	// the pass happened to run, and a stopped elaboration leaves no design to
	// lint or to continue from. An edit, or the pass's time limit (see
	// PassLimits), ends it early, and then the pass keeps nothing. svparse's
	// own limits (instances, depth, generate iterations) bound a runaway
	// design, and say so in a diagnostic.
	if cancelled() {
		return nil, false
	}
	var reused time.Duration
	if s.design == nil || s.designGen != s.gen {
		began := time.Now()
		design, ds := s.elaborate(run, s.comp, elab.Options{CheckAssignments: cfg.checkAssignments, Previous: s.design})
		if cancelled() {
			return nil, false // part of a design must not be kept
		}
		s.design, s.designDiags, s.designGen = design, ds, s.gen
		s.designCost = time.Since(began)
	} else {
		reused = s.designCost
	}
	want(s.designDiags)
	if cfg.lint != nil {
		set.AddAll(lint.Run(run, lint.Input{Comp: s.comp, Design: s.design, Comments: s.directives, Files: files}, *cfg.lint))
	}
	if cancelled() {
		return nil, false
	}
	byFile := map[string][]diag.Diagnostic{}
	for _, d := range set.Sorted() {
		switch d.Code {
		case diag.CodeSyntaxError, diag.CodePreprocessorError:
			continue // the index reports these
		}
		byFile[d.Range.File] = append(byFile[d.Range.File], d)
	}
	if files == nil {
		s.fullCost = time.Since(start) + reused
	}
	return byFile, true
}

// SetLint turns lint findings in Diagnostics on, with cfg, or off with nil.
// Findings already computed are discarded.
func (s *Service) SetLint(cfg *lint.Config) {
	s = s.checker
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.lint = cfg
	s.cfgGen++
}

// SetCheckAssignments turns the type checks of assignments in Diagnostics on or
// off. Findings already computed are discarded.
func (s *Service) SetCheckAssignments(on bool) {
	s = s.checker
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.checkAssignments = on
	s.cfgGen++
}

// Package lspserver implements sigils' LSP request handlers on top of
// github.com/tliron/glsp, which owns the JSON-RPC transport, message
// framing, and protocol-level lifecycle gating (rejecting requests before
// initialize, after shutdown, etc.).
package lspserver

import (
	"context"
	"sync"
	"time"

	"github.com/tliron/commonlog"
	"github.com/tliron/glsp"

	"github.com/jfetkotto/sigils/internal/document"
	"github.com/jfetkotto/sigils/internal/semantic"
	"github.com/jfetkotto/sigils/internal/sv"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// Server holds sigils' own state behind the glsp protocol handler callbacks.
// Beyond what glsp's protocol.Handler already manages (initialize/shutdown
// gating), it tracks: whether shutdown preceded exit (for the process exit
// code), the resolved workspace root/config/discoverer, the declaration
// index that backs goto-definition, the semantic service (sem) and the
// debounced semantic diagnostics pass that publishes its results (semDiags
// and its timers), the debounced macro rescan, and the cancel func for the
// background indexing/file-watching goroutine started at Initialize.
type Server struct {
	log   commonlog.Logger
	docs  *document.Store
	index *sv.Index
	// includes remembers where includes were found and their text, between scans.
	includes *includeCache
	// sem is the semantic service over svparse's semantic model. It answers
	// what names and expressions mean (types, widths, constant values) for
	// hover, runs the semantic, elaboration and lint diagnostics, answers
	// definition, references and rename when semanticNavigation is on, and
	// produces the semantic tokens.
	sem *semantic.Service

	mu               sync.Mutex
	root             string
	cfg              workspace.Config
	discoverer       workspace.Discoverer
	shutdownReceived bool
	watchCancel      context.CancelFunc
	snippetSupport   bool
	// notify sends a server-initiated notification to the client (e.g.
	// textDocument/publishDiagnostics). Captured once from Initialize's own
	// *glsp.Context, whose Notify closes over the connection-lifetime
	// jsonrpc2.Conn (not a per-request context that dies when the handler
	// returns -- confirmed by reading glsp/sourcegraph-jsonrpc2 directly),
	// so it's safe to reuse from background goroutines (buildIndex's
	// worker pool, watch.go's cascade) well after Initialize itself
	// returns. nil until Initialize runs.
	notify glsp.NotifyFunc

	// published records, per URI, the diagnostics last sent to the client,
	// so an unchanged list isn't sent again. See diagnosticsChanged.
	published map[string][]shownDiagnostic

	// semDiags holds the semantic diagnostics last computed, by file; guarded
	// by mu. semTimer debounces recomputing them after the index changes (see
	// scheduleSemantic), semanticDebounce is its delay, and semanticDone, if
	// set, is called after each recomputation so a test can wait for it.
	semDiags         map[string][]shownDiagnostic
	semTimer         *time.Timer
	semanticDebounce time.Duration
	semanticDone     func()

	// The semantic pass has two forms (see refreshSemantic): a full one over
	// the workspace and a scoped one over the files changed since the last
	// pass. semDirty holds those files; semLastFull is how long the last full
	// pass took, and the scoped form is used once that exceeds semScopedAfter;
	// semFullTimer brings the full pass back semFullDelay after the last edit
	// (semFullPending says it is armed), semForceFull makes the next pass full.
	semDirty       map[string]bool
	semLastFull    time.Duration
	semHaveFull    bool
	semForceFull   bool
	semFullPending bool
	semFullTimer   *time.Timer
	semFullDelay   time.Duration
	semScopedAfter time.Duration
	// semGaveUpGen is the generation whose pass was last given up for running
	// past the time limit and logged (see gaveUp), and semGaveUpLogged says
	// that has happened; semGaveUpShown says a give-up has been shown to the
	// user in this session (since Initialize). All guarded by mu.
	semGaveUpGen    uint64
	semGaveUpLogged bool
	semGaveUpShown  bool
	// semLimit is the time limit of a pass, and semLimitSource says where it
	// came from, for the message that a pass was given up; guarded by mu.
	semLimit       time.Duration
	semLimitSource string
	// indexing counts the readings of the workspace now running (see
	// beginIndexing); guarded by mu. No semantic pass starts while it is not
	// zero.
	indexing int
	// syntaxHeld collects the files whose diagnostics were not shown because
	// the workspace's include directories and macros were not yet set up
	// (see holdSyntax), and syntaxOpened the documents opened meanwhile, with
	// the text each was closed with if it has been (see noteClosed); both
	// are nil when nothing is held. syntaxHoldAll says every file is held,
	// not only those in syntaxHeld. scanConfigured says the setup has been
	// done once. All are guarded by mu.
	syntaxHeld     map[string]bool
	syntaxOpened   map[string]*string
	syntaxHoldAll  bool
	scanConfigured bool

	// tokMu guards tokens, the lexed form of each open document -- see
	// tokensFor.
	tokMu  sync.Mutex
	tokens map[string]cachedTokens

	// rescanned holds the files whose includes a scan changed, for watchFiles.
	rescanned includeChanges

	// watchDebounce is set once by NewServer -- see defaultWatchDebounce.
	watchDebounce time.Duration
	// macroTimer brings files up to date macroDebounce after a `define
	// changes (see scheduleMacros); macroDone, if set, is called when it has.
	macroTimer    *time.Timer
	macroDebounce time.Duration
	macroDone     func()
	// syncMu is held by whoever brings the index in line with the disk: a
	// reading of the workspace, a watcher batch, a discard or refreshMacros. Without
	// it one that had read a file, or listed it as stale, could write it after
	// another had scanned a newer text or dropped it, and nothing would notice.
	// A message handler must not take it, as a reading may take long.
	syncMu sync.Mutex

	// discards is guarded by mu and nil whenever no worker is running.
	discards *discardWorker

	// includerTimers holds, by includer URI, the rescan scheduleIncluder has
	// waiting after an edit to a header it includes; guarded by mu.
	// includerDone, if set, is called after each such rescan.
	includerTimers   map[string]*time.Timer
	includerDebounce time.Duration
	includerDone     func()

	// watchArmed, if set, is called each time watchFiles has registered all
	// of its directories, so a test can wait for that instead of sleeping.
	watchArmed func()
}

// NewServer returns a Server with an empty index, logging to log. Nothing
// is indexed until Initialize runs.
func NewServer(log commonlog.Logger) *Server {
	index := sv.NewIndex()
	sem := semantic.New(func() semantic.Snapshot { snap := index.Snapshot(); return semantic.Snapshot(snap) })
	sem.SetGeneration(index.ASTGeneration)
	s := &Server{
		log:       log,
		docs:      document.NewStore(),
		index:     index,
		sem:       sem,
		includes:  newIncludeCache(),
		published: make(map[string][]shownDiagnostic),
		semDiags:  make(map[string][]shownDiagnostic),

		semanticDebounce: defaultSemanticDebounce,
		semDirty:         make(map[string]bool),
		semFullDelay:     defaultSemanticFullDelay,
		semScopedAfter:   defaultScopedAfter,
		tokens:           make(map[string]cachedTokens),

		watchDebounce: defaultWatchDebounce,
		macroDebounce: defaultMacroDebounce,

		includerTimers:   make(map[string]*time.Timer),
		includerDebounce: defaultIncluderDebounce,
	}
	index.OnStaleMacros(s.scheduleMacros)
	s.rescanned.wake = make(chan struct{}, 1)
	index.OnIncludes(s.rescanned.add)
	s.setPassLimit(workspace.Config{})
	return s
}

// ShutdownReceived reports whether a shutdown request has been handled,
// which decides the process exit code after exit.
func (s *Server) ShutdownReceived() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shutdownReceived
}

// SnippetSupport reports whether the client said, at Initialize, that it
// accepts snippet-format completion items.
func (s *Server) SnippetSupport() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snippetSupport
}

// setNotify configures the func used to send server-initiated
// notifications -- see the Server.notify field's doc comment.
func (s *Server) setNotify(notify glsp.NotifyFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notify = notify
}

// getNotify returns the current notify func, or nil if Initialize hasn't
// run yet.
func (s *Server) getNotify() glsp.NotifyFunc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notify
}

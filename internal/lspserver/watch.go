package lspserver

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/jfetkotto/sigils/internal/document"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// defaultWatchDebounce is how long watchFiles waits after the last file
// event before acting on the accumulated batch. Many tools save via a temp
// file plus rename (several events per save), and a filelist change
// triggers a full workspace rebuild -- reacting per event would re-read
// files and rebuild the workspace several times for one logical change.
// NewServer copies it into Server.watchDebounce, which a test can shorten
// on its own instance without touching any other test's server.
const defaultWatchDebounce = 500 * time.Millisecond

// maxFilelistRetry is the longest watchFiles waits before it tries again to
// read a filelist that is there but could not be read. Nothing may tell of the
// moment it can be: an error of a network filesystem passes without an event.
const maxFilelistRetry = time.Minute

// watchFiles watches the parent directories of every discovered source
// file and filelist file for on-disk changes, keeping the index fresh for
// edits made outside the editor (a teammate's commit landing via a
// workspace refresh, a codegen tool regenerating a file, etc). It watches
// directories rather than the files themselves and filters by name,
// per fsnotify's own guidance: many tools save by writing a temp file and
// renaming it over the original, which replaces the inode a per-file
// watch would be attached to.
//
// It returns true when a new listing is ready after a filelist change. The caller
// should rebuild the index and call watchFiles again, since the file set
// a changed filelist names may be different now. It returns false if ctx
// was cancelled or the watcher couldn't be started at all. Events are
// debounced (see defaultWatchDebounce): a burst of writes coalesces into one
// re-read per touched source file, or one rebuild if any filelist was
// touched.
//
// r is what the reading of the workspace that found the files leaves for the
// watch to finish; a nil r leaves nothing. Three rules bring the index to what
// a fresh reading would give, whatever happened to a file and when:
//
//   - A change made after a file was read and before its directory is watched
//     produces no event, so r.missed looks for one once everything is watched,
//     and it is handled as if its event had arrived.
//   - A file whose `include did not resolve is scanned again when a file the
//     include may mean appears (see headerWatch).
//   - A header that any scan is the first to reach, also an edit's or the macro
//     timer's (see includeChanges), is watched, and only then read, as a changed
//     file.
//
// A filelist that is there but could not be read is tried again, ever more
// seldom, until it can be.
//
// Known limitations: a brand-new file that isn't yet referenced by any watched
// filelist won't be picked up until either the filelist is edited to reference
// it (which does trigger a full rescan) or the server restarts. A directory
// that is not there when it would be watched is not watched when it appears,
// nor is one that is deleted while it is watched and made again. A symlink that
// is made to lead elsewhere goes unnoticed, unless a filelist names the link
// itself and it led nowhere; the target of a dangling symlink that an include
// names is not watched. A header that appears earlier in the search order than
// the one an `include found does not have the includer scanned again. A very
// large workspace's file set can also exceed the host OS's watch-handle limit
// (e.g. Linux's inotify instance limit); when that happens, watching degrades
// to "some files aren't live-reindexed until restart" rather than failing
// outright. A header that nothing includes any more stays in the index until
// the workspace is next read, and what a removed file's scan last reported
// about a header stays until the header or another file that includes it is
// scanned. A header's own scan starts from the macros its first includer left,
// and is not made again when those change. A listed file or a header that is
// there but cannot be read is tried once more, and then only when it changes.
// On macOS and the BSDs a file that comes and goes within moments may give no
// event, and neither does a new file whose name sorts after that of a dangling
// symlink in its directory. Where names ignore case or the Unicode form of an
// accent, as on macOS, a file named otherwise than it is stored is read but its
// changes are not noticed. An edit's rescan of a header's includer runs beside
// this, and if the includer changes on disk just then it may be left out of
// date.
func (s *Server) watchFiles(ctx context.Context, sourceFiles []workspace.SourceFile, filelistPaths []string, r *reading) bool {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		s.log.Warningf("file watching: could not start: %s", err)
		return false
	}
	defer watcher.Close()

	sourceByPath := make(map[string]string, len(sourceFiles)) // resolved path -> logical path
	filelistSet := make(map[string]bool, len(filelistPaths))
	dirs := make(map[string]bool)

	for _, f := range sourceFiles {
		sourceByPath[f.ResolvedPath] = f.LogicalPath
		dirs[filepath.Dir(f.ResolvedPath)] = true
	}
	for _, p := range filelistPaths {
		filelistSet[p] = true
		dirs[filepath.Dir(p)] = true
	}
	watch := func(dir string) {
		dirs[dir] = true
		if err := watcher.Add(dir); err != nil {
			s.log.Warningf("file watching: could not watch %s: %s", dir, err)
		}
	}
	for dir := range dirs {
		watch(dir)
	}
	if r == nil {
		r = &reading{}
	}
	if r.known == nil {
		r.known = make(map[string]bool, len(sourceFiles))
		for _, f := range sourceFiles {
			r.known[pathToURI(f.LogicalPath)] = true
		}
	}
	headers := headerWatch{s: s, includeDirs: r.includeDirs, looked: make(map[string]bool)}
	rescan := make(map[string]bool)    // URIs to scan again though they have not changed
	pending := make(map[string]string) // resolved event path -> logical path
	// followIncludes watches the headers that scans have reached, or looked for
	// in vain, since it was last called. A file that is not the workspace's, but
	// only open in the editor, does not bring its headers in.
	followIncludes := func() {
		for _, uri := range s.rescanned.take() {
			if !r.known[uri] {
				continue
			}
			for _, header := range s.index.IncludesOf(uri) {
				path, err := uriToPath(header)
				if err != nil || r.known[header] {
					continue
				}
				r.known[header] = true
				sourceByPath[path] = path
				if dir := filepath.Dir(path); !dirs[dir] {
					watch(dir)
				}
				pending[path] = path
			}
		}
		headers.look(ctx, func(dir string) {
			if !dirs[dir] {
				watch(dir)
			}
		}, rescan)
	}
	followIncludes()
	if s.watchArmed != nil {
		s.watchArmed()
	}

	// Debounce state: nothing is acted on until the timer has been quiet
	// for s.watchDebounce after the last relevant event. timerC stays nil
	// (never selectable) until the first event arms the timer.
	var timer *time.Timer
	var timerC <-chan time.Time
	armTimer := func() {
		if timer == nil {
			timer = time.NewTimer(s.watchDebounce)
			timerC = timer.C
		} else {
			timer.Reset(s.watchDebounce)
		}
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	rebuildPending := false
	if r.missed != nil {
		var files []workspace.SourceFile
		files, rebuildPending = r.missed()
		for _, f := range files {
			pending[f.ResolvedPath] = f.LogicalPath
		}
	}
	if len(pending) > 0 || len(rescan) > 0 || rebuildPending {
		s.log.Infof("files changed on disk while the workspace was read (%d changed, %d with an include that now resolves, filelist changed: %t); catching up shortly", len(pending), len(rescan), rebuildPending)
		armTimer()
	}

	var retryC <-chan time.Time
	if r.retry != nil {
		retryC = time.After(*r.retryAfter)
	}

	for {
		select {
		case <-ctx.Done():
			return false

		case <-s.rescanned.wake:
			armTimer()

		case <-retryC:
			*r.retryAfter = min(2**r.retryAfter, maxFilelistRetry)
			if r.retry() {
				return true
			}
			retryC = time.After(*r.retryAfter)

		case event, ok := <-watcher.Events:
			if !ok {
				return false
			}
			// Remove and Rename matter as much as Write and Create: a
			// branch switch that deletes a source file usually leaves the
			// filelist untouched, and removeStaleFiles (the only other
			// path that drops an index entry) runs only when a FILELIST
			// changes. Without this the file's declarations stay
			// resolvable forever -- and rename would emit a TextEdit into
			// it, which most clients apply by recreating the file.
			//
			// Whether the path is gone or merely replaced is decided at
			// flush time, not here: an editor's atomic save is a rename,
			// so Rename(x) is routinely followed by Create(x) within the
			// same debounce window and the file is still there when the
			// batch drains. See syncFromDisk.
			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Rename) == 0 {
				continue
			}

			if event.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 {
				s.includes.Invalidate() // a header may have appeared or gone
			}

			if filelistSet[event.Name] {
				if !rebuildPending {
					s.log.Infof("%s changed on disk; rescanning the workspace shortly", event.Name)
				}
				rebuildPending = true
				armTimer()
				continue
			}

			logicalPath, isSource := sourceByPath[event.Name]
			if !isSource {
				if event.Op&fsnotify.Create != 0 {
					// A scan that missed it may not be written yet: that one's
					// report has it looked for again.
					delete(headers.looked, event.Name)
					for _, uri := range s.index.MissedBy(event.Name) {
						rescan[uri] = true
						armTimer()
					}
				}
				continue
			}
			pending[event.Name] = logicalPath
			armTimer()

		case <-timerC:
			if rebuildPending {
				if r.rediscover == nil || r.rediscover() {
					return true
				}
				// Keep the old watches and process pending source changes.
				// Discovery may recover without another filelist edit.
				rebuildPending = false
				retryC = time.After(*r.retryAfter)
			}
			eventPaths := make([]string, 0, len(pending))
			changed := make([]string, 0, len(pending))
			for eventPath, logicalPath := range pending {
				eventPaths = append(eventPaths, eventPath)
				changed = append(changed, pathToURI(logicalPath))
			}
			s.syncMu.Lock()
			forEachParallel(ctx, len(eventPaths), func(i int) {
				s.syncFromDisk(eventPaths[i], pending[eventPaths[i]])
			})
			clear(pending)
			s.cascadeReindexDependents(ctx, changed, slices.Collect(maps.Keys(rescan))...)
			s.syncMu.Unlock()
			clear(rescan)
			followIncludes()
			if len(pending) > 0 || len(rescan) > 0 {
				armTimer()
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return false
			}
			s.log.Warningf("file watching error: %s", err)
		}
	}
}

// syncFromDisk brings one watched source file's index entries back in line
// with what is actually on disk -- rescanning it, or dropping it if it is
// gone -- unless the document is open in the editor, in which case the
// live buffer is authoritative and neither applies.
//
// The read is what decides which: a single os.ReadFile rather than a stat
// followed by a read, so a file recreated between the two can't be
// mistaken for a deleted one.
func (s *Server) syncFromDisk(eventPath, logicalPath string) {
	uri := pathToURI(logicalPath)
	if _, open := s.docs.Get(document.URI(uri)); open {
		return
	}
	data, err := os.ReadFile(eventPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.publishDiagnostics(s.index.RemoveFile(uri))
		s.log.Infof("dropped %s from the index (removed on disk)", logicalPath)
	case err != nil:
		s.log.Warningf("file watching: could not reread %s: %s", eventPath, err)
	default:
		s.publishDiagnostics(s.index.SetFile(uri, string(data)))
		s.log.Infof("reindexed %s after an on-disk change", logicalPath)
	}
}

// cascadeReindexDependents re-reads and re-scans every file that
// `include s one of changed (each already reindexed by the caller), so a
// saved header's effect on the files that include it -- resolved macros,
// conditional-compilation state, declarations attributed through it --
// catches up in the same debounced batch rather than waiting for those
// files' own next edit. Scoped to the on-disk/save path only (this is
// watchFiles' own debounced tick), not live didChange keystrokes -- an
// unsaved edit to a widely-included header doesn't synchronously re-scan
// every dependent on every keystroke. That is a deliberate tradeoff: the
// dependents catch up when the header is saved.
//
// One pass over each changed URI's own Dependents is enough, with no
// further transitive cascade: sv.Index.Dependents(uri) already returns
// every file whose *own* last scan resolved an `include to uri, directly
// or transitively (svparse's preprocessor flattens an included file's own
// includes into the same resolver instance) -- so if Z includes X which
// includes Y, Z's own last scan already recorded Y as a dependency too,
// and Dependents(Y) already lists Z directly, not just X.
//
// The dependents are rescanned in parallel (see forEachParallel): a header
// every module includes can have thousands of them, and this runs inside
// watchFiles' event loop, so every other file event waits for it. ctx is
// watchFiles' own, so Shutdown interrupts a long cascade too.
//
// A file with an unresolved `include that one of changed may satisfy is
// rescanned with them, as are the files in also.
func (s *Server) cascadeReindexDependents(ctx context.Context, changed []string, also ...string) {
	seen := make(map[string]bool, len(changed))
	for _, uri := range changed {
		seen[uri] = true
	}
	var deps []string
	add := func(uris []string) {
		for _, dep := range uris {
			if !seen[dep] {
				seen[dep] = true
				deps = append(deps, dep)
			}
		}
	}
	add(also)
	for _, uri := range changed {
		add(s.index.Dependents(uri))
		if path, err := uriToPath(uri); err == nil {
			add(s.index.MissedBy(path))
		}
	}
	forEachParallel(ctx, len(deps), func(i int) { s.reindexURI(deps[i]) })
}

// reindexURI re-scans uri -- from its open editor buffer if it has one,
// otherwise re-read from disk -- and replaces its index entries. Unlike
// syncFromDisk, an open buffer is NOT skipped here: this is called for
// a *dependent* of some other file whose `include d content just changed
// (see cascadeReindexDependents), so even though uri's own text hasn't
// changed, what it resolves to (macros, conditional-compilation state,
// declarations reached through the include) has -- an open dependent
// needs its diagnostics/declarations refreshed from the buffer just as
// much as an on-disk one needs them refreshed from disk, or its
// declarations/diagnostics stay stale until its own next keystroke.
// A no-op if uri isn't a resolvable file:// URI.
func (s *Server) reindexURI(uri string) {
	if s.scanOpenBuffer(uri) {
		s.log.Infof("reindexed open buffer %s after a change it depends on", uri)
		return
	}
	path, err := uriToPath(uri)
	if err != nil {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		s.log.Warningf("file watching: could not reread %s: %s", path, err)
		return
	}
	s.publishDiagnostics(s.index.SetFile(uri, string(data)))
	s.log.Infof("reindexed %s after a change it depends on", path)
}

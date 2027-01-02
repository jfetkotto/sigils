package lspserver

import (
	"context"
	"os"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/jfetkotto/sigils/internal/document"
	"github.com/jfetkotto/sigils/internal/sv"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// buildIndex enumerates every source file the given discoverer resolves
// and scans each for declarations, occurrences and the parse tree. It also
// registers the reference files' scopes and builds the shared macro unit
// (shareMacros). It returns the discovered file list so the caller
// can arm file watches against the same set. It's kicked off in the
// background from Initialize -- a real company workspace's file set can be
// large enough that blocking the LSP handshake on it would hang the
// editor.
//
// If discoverer is a workspace.FilelistProvider, its captured `+incdir+`/
// `+define+` are (re)wired into the index before scanning, so this pass's
// own scans resolve `include and `ifdef against the current configuration
// -- done on every call, not just once, since a filelist edit can change
// either between rebuilds. Wired in *after* discovery (in applyDiscovery), not
// before: a FilelistProvider's IncludeDirs/Defines only reflect its own
// last Files() call, which hasn't happened yet on entry to this function.
func (s *Server) buildIndex(ctx context.Context, discoverer workspace.Discoverer) []workspace.SourceFile {
	return s.applyDiscovery(ctx, discoverer, s.discover(ctx, discoverer))
}

// discovery is what discover found: the source files, and whether at least
// one root could be read (or there were none). stamps is filled in as the files
// are read.
type discovery struct {
	files  []workspace.SourceFile
	ok     bool
	stamps *readStamps
}

// discover lists the workspace's source files. It reads the filelists but not
// the index, so it is split from applyDiscovery for indexAndWatch: while a
// filelist is read again, the index still holds the whole workspace as it was
// and the semantic pass can go on answering edits.
func (s *Server) discover(ctx context.Context, discoverer workspace.Discoverer) discovery {
	roots, err := discoverer.Roots(ctx)
	if err != nil {
		s.log.Warningf("indexing: could not list workspace roots: %s", err)
		return discovery{stamps: newReadStamps()}
	}

	ok := len(roots) == 0
	var all []workspace.SourceFile
	for _, root := range roots {
		files, err := discoverer.Files(ctx, root)
		if err != nil {
			s.log.Warningf("indexing: could not list files under %s: %s", root.Path, err)
			continue
		}
		ok = true
		all = append(all, files...)
	}
	return discovery{files: all, ok: ok && ctx.Err() == nil, stamps: newReadStamps()}
}

// applyDiscovery is the part of buildIndex that changes the index: it sets up
// the configuration found and scans the files. It returns found's files, or
// nil on discovery failure, when it changes nothing.
func (s *Server) applyDiscovery(ctx context.Context, discoverer workspace.Discoverer, found discovery) []workspace.SourceFile {
	if !found.ok {
		return nil
	}
	all := found.files
	s.includes.stamps.Store(found.stamps) // before anything scans with this reading's configuration

	if fp, ok := discoverer.(workspace.FilelistProvider); ok {
		s.includes.Invalidate()
		s.index.SetIncludeResolverFactory(newBufferedIncludeResolverFactory(fp.IncludeDirs(), s.includes, s.openText))
		s.index.SetInitialMacros(fp.Defines())
	} else {
		s.index.SetIncludeResolverFactory(nil)
		s.index.SetInitialMacros(nil)
	}

	// A reference file is scanned under the macros and include directories of
	// the filelist that reached it, and stays out of the semantic model; see
	// sv.FileScope.
	scopes := make(map[string]sv.FileScope)
	references := 0
	for _, file := range all {
		if file.Reference {
			references++
			scopes[pathToURI(file.LogicalPath)] = sv.FileScope{
				Macros:         file.Defines,
				IncludeFactory: newBufferedIncludeResolverFactory(file.IncludeDirs, s.includes, s.openText),
				Reference:      true,
			}
		}
	}

	s.index.SetFileScopes(scopes)
	s.sem.Edited()

	// The design's files share macros, which has to be worked out in order
	// before they are scanned.
	s.shareMacros(discoverer, all)

	// Scans from here on have the configuration; see holdSyntax.
	s.configureSyntax()

	// Reading and scanning are then per-file independent, so fan out across
	// the CPUs -- on a company-sized workspace a serial scan makes startup
	// noticeably slow. On cancellation the returned file list can exceed
	// what was actually indexed, which is fine because cancellation only
	// happens at shutdown, when the caller is about to exit anyway.
	var indexed atomic.Int64
	forEachParallel(ctx, len(all), func(i int) {
		file := all[i]
		uri := pathToURI(file.LogicalPath)
		// The live editor buffer is authoritative while open (same
		// reasoning as syncFromDisk/removeStaleFiles) -- but this rebuild
		// pass can be running because a filelist edit just changed the
		// workspace's `+incdir+`/`+define+` (the resolver factory/initial
		// macros wired in above), which an open file's index entry needs
		// to reflect too. So its text still comes from the buffer, never
		// disk, but it's re-scanned through SetFile like everything else
		// rather than left untouched with whatever config was active at
		// its last keystroke.
		//
		// It is stamped all the same: it may be closed, and then change on
		// disk, before it is watched.
		found.stamps.noteFile(file)
		if s.scanOpenBuffer(uri) {
			indexed.Add(1)
			return
		}
		data, err := os.ReadFile(file.ResolvedPath)
		if err != nil {
			s.log.Warningf("indexing: could not read %s: %s", file.ResolvedPath, err)
			found.stamps.noteFailed(file.LogicalPath)
			return
		}
		s.publishDiagnostics(s.index.SetFile(uri, string(data)))
		indexed.Add(1)
	})

	if references > 0 {
		s.log.Infof("indexed %d source file(s) (%d from reference filelists)", indexed.Load(), references)
	} else {
		s.log.Infof("indexed %d source file(s)", indexed.Load())
	}
	return all
}

// holdSyntax holds back the syntax errors of every file until the first
// reading of the workspace has set up its include directories and macros. A
// file opened before then is parsed without them, so an `include it names
// cannot be found and what that header defines is missing: errors that the
// file would not show had it been opened a moment later. Later readings change
// a configuration that is already in place, and hold nothing.
func (s *Server) holdSyntax() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.scanConfigured && s.syntaxHeld == nil {
		s.syntaxHeld, s.syntaxOpened, s.syntaxHoldAll = make(map[string]bool), make(map[string]*string), true
	}
}

// holdSyntaxOf reports whether uri's diagnostics are held, and if so records
// it for releaseSyntax. Until configureSyntax every file is held; after it,
// the files held already and the documents opened before it, whose last scan
// may still lack the configuration until the reading or releaseSyntax has
// scanned them again.
func (s *Server) holdSyntaxOf(uri string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.syntaxHeld == nil {
		return false
	}
	if _, opened := s.syntaxOpened[uri]; !s.syntaxHoldAll && !s.syntaxHeld[uri] && !opened {
		return false
	}
	s.syntaxHeld[uri] = true
	return true
}

// noteOpened records a document opened while every file is held, so that
// releaseSyntax can scan it again if the reading does not.
func (s *Server) noteOpened(uri string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.syntaxHoldAll {
		s.syntaxOpened[uri] = nil
	}
}

// noteClosed keeps the last text of a document that noteOpened recorded, for
// releaseSyntax to scan if the file cannot be read from disk (a new file that
// was never saved): the index keeps a closed document's last text then, and
// it has to be the text scanned with the configuration.
func (s *Server) noteClosed(uri, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, opened := s.syntaxOpened[uri]; opened {
		s.syntaxOpened[uri] = &text
	}
}

// configureSyntax marks the include directories and macros as set up: a scan
// from now on has them, so its diagnostics need not be held.
func (s *Server) configureSyntax() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syntaxHoldAll, s.scanConfigured = false, true
}

// releaseSyntax ends the hold once the first reading has scanned every file it
// found (rescanned), includers before the headers they include. A document
// opened during the hold that the reading did not scan is scanned again with
// the configuration: from its buffer if it is still open, and if it was
// closed, from disk (or, for a file not on disk, from the text it was closed
// with). Every held file the client is shown (see shownAndDesign) then has
// its diagnostics published.
func (s *Server) releaseSyntax(rescanned map[string]bool) {
	s.mu.Lock()
	held, opened := s.syntaxHeld, s.syntaxOpened
	s.syntaxHeld, s.syntaxOpened = nil, nil
	s.syntaxHoldAll, s.scanConfigured = false, true
	s.mu.Unlock()
	for uri, closedText := range opened {
		if !rescanned[uri] && !s.scanOpenBuffer(uri) {
			s.rescanClosed(uri, closedText)
		}
	}
	uris := make([]string, 0, len(held))
	for uri := range held {
		uris = append(uris, uri)
	}
	shown, _ := s.shownAndDesign(uris)
	s.publish(shown)
}

// rescanClosed scans a closed document from disk, or from closedText when it
// is not on disk, as TextDocumentDidClose does. It runs on the indexing
// goroutine, so the document may be opened again while it scans; the buffer
// is then authoritative, and is scanned once more after this scan has been
// written. Either a didOpen's own scan comes after that write, or the check
// below sees the document open, so the disk text never replaces the buffer.
func (s *Server) rescanClosed(uri string, closedText *string) {
	path, err := uriToPath(uri)
	if err != nil {
		return
	}
	text := ""
	if data, err := os.ReadFile(path); err == nil {
		text = string(data)
	} else if closedText != nil {
		text = *closedText
	} else {
		return
	}
	var touched []string
	scanned := !s.index.ScanIsCurrent(uri, text)
	if scanned {
		touched = s.index.SetFile(uri, text)
	} else {
		touched = []string{uri}
	}
	if s.scanOpenBuffer(uri) {
		return
	}
	s.publishDiagnostics(touched)
	if scanned {
		s.rescanIncluder(uri)
	}
}

// forEachParallel calls fn(i) for every i in [0, n), spread across
// GOMAXPROCS goroutines, and returns once every call has finished. Every
// bulk rescan (startup indexing, include discovery, the watcher's
// debounced batch and the cascade after a header save) goes through it:
// each file's read and scan is independent of the others, Index.SetFile is
// thread-safe, and its preprocess, parse and adapt pass (the expensive part)
// runs before it takes the index lock.
//
// Cancelling ctx stops new calls from starting, so Shutdown never has to
// wait out a full pass; calls already running finish.
func forEachParallel(ctx context.Context, n int, fn func(i int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), n) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		})
	}
	wg.Wait()
}

// indexAndWatch builds the index and then watches the discovered files
// (and, for a FilelistProvider, the filelist files themselves) for on-disk
// changes, rebuilding whenever a filelist changes (the file set it names
// may have changed) and looping to re-arm watches against the fresh file
// set. Files a previous pass discovered but the latest one didn't (e.g. a
// filelist edit removed them from the workspace view) are dropped from the
// index, so their symbols stop resolving and rename can't emit edits for
// files no longer in the project. It runs in the background until ctx is
// cancelled (see Server.Shutdown) or file watching can't start at all.
//
// Each reading is bracketed by beginIndexing and endIndexing, here and nowhere
// else, so the semantic pass waits for it and the count stays balanced. The
// first is begun before indexAndWatch returns, so the caller has closed the
// gate before it handles another message: until then the index is empty or
// partly read. A later reading is begun only once its discovery has returned,
// before it changes the index: until then the index holds the whole workspace
// as last read, so holding the pass would only delay diagnostics, and
// indefinitely if a filelist could not be read.
//
// ended is closed once nothing is read or watched any more.
func (s *Server) indexAndWatch(ctx context.Context, discoverer workspace.Discoverer) (ended <-chan struct{}) {
	s.holdSyntax()
	s.beginIndexing()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var prev map[string]bool
		retryAfter := s.watchDebounce
		var found discovery
		discover := func() bool {
			found = s.discover(ctx, discoverer)
			return found.ok
		}
		if !discover() {
			// Until the first listing succeeds we have no configuration.
			// Keep both holds so even unlisted buffers opened during a
			// retry are scanned again with the workspace's settings.
			r := &reading{retry: discover, retryAfter: &retryAfter}
			if ctx.Err() != nil || !s.watchFiles(ctx, nil, nil, r) {
				s.releaseSyntax(nil)
				s.endIndexing()
				return
			}
			retryAfter = s.watchDebounce
		}
		for first := true; ; first = false {
			if !first {
				s.beginIndexing()
			}
			var files []workspace.SourceFile
			files, prev = s.applyRebuild(ctx, discoverer, found, prev)
			s.endIndexing()
			if ctx.Err() != nil {
				return
			}

			var filelists []string
			r := &reading{known: prev, missed: func() ([]workspace.SourceFile, bool) {
				return s.changedSinceRead(ctx, discoverer, found, files)
			}}
			r.rediscover = func() bool {
				if !discover() {
					// A failed listing can also follow an unreadable filelist
					// becoming readable. Retry the whole discovery from now on.
					r.retry = discover
				}
				return found.ok
			}
			if fp, ok := discoverer.(workspace.FilelistProvider); ok {
				filelists = fp.VisitedFilelists()
				r.includeDirs = allIncludeDirs(fp.IncludeDirs(), found.files)
			}
			r.retryAfter = &retryAfter
			if fc, ok := discoverer.(workspace.FilelistChecker); ok && fc.FilelistsUnreadable() {
				r.retry = func() bool {
					return fc.FilelistReadable() && r.rediscover()
				}
			} else {
				retryAfter = s.watchDebounce
			}

			if !s.watchFiles(ctx, files, filelists, r) {
				return
			}
		}
	}()
	return done
}

// rebuildIndex runs one full discovery+scan pass and reconciles the index
// with its result: discovered files are (re)scanned in via buildIndex, any
// file reached only via another file's `include gets its own direct scan
// too (see scanIncludeDiscoveredFiles), and anything prev contains that
// this pass didn't rediscover either way is dropped. It returns the full
// file set (for arming watches) and the URI set to pass back as prev on
// the next pass.
func (s *Server) rebuildIndex(ctx context.Context, discoverer workspace.Discoverer, prev map[string]bool) ([]workspace.SourceFile, map[string]bool) {
	return s.applyRebuild(ctx, discoverer, s.discover(ctx, discoverer), prev)
}

// applyRebuild is the part of rebuildIndex that comes after discovery, and the
// only part that changes the index.
func (s *Server) applyRebuild(ctx context.Context, discoverer workspace.Discoverer, found discovery, prev map[string]bool) ([]workspace.SourceFile, map[string]bool) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	if !found.ok || ctx.Err() != nil {
		// A failed listing says nothing about which files have gone.
		// Release any documents held during the first reading.
		s.releaseSyntax(nil)
		return nil, prev
	}
	files := s.applyDiscovery(ctx, discoverer, found)
	// A header scanned for itself may include one that no listed file's scan
	// reached, as it has other macros then, so this goes on until none is new.
	// watchFiles would find them too, but after the semantic pass had begun.
	var unread []workspace.SourceFile
	for {
		headers, failed := s.scanIncludeDiscoveredFiles(ctx, append(files, unread...), found.stamps)
		files, unread = append(files, headers...), append(unread, failed...)
		if len(headers) == 0 {
			break
		}
	}

	current := make(map[string]bool, len(files))
	for _, f := range files {
		current[pathToURI(f.LogicalPath)] = true
	}
	s.removeStaleFiles(prev, current)
	s.releaseSyntax(current)
	// Only now: a header that could not be read has not been scanned, but it
	// has to be watched, and dropped later if nothing includes it any more.
	for _, f := range unread {
		current[pathToURI(f.LogicalPath)] = true
	}
	return append(files, unread...), current
}

// scanIncludeDiscoveredFiles finds every URI discovered's own freshly-
// recorded dependency data (sv.Index.IncludesOf) says is `include d --
// already the full transitive set per file, since svparse's preprocessor
// flattens an included file's own includes into the same resolver
// instance -- and gives each its own direct SetFile call: a file
// populated only as a side effect of scanning its includer has
// declarations but no occurrences of its own (see sv.Index.SetFile's doc
// comment) and no dependency-graph entry for its own includes, if it has
// any -- both only ever come from a direct scan. Returns SourceFile-shaped
// entries for them so the caller can fold them into the watched file set,
// and the returned+discovered union into the staleness check, too. unread
// holds those that could not be read, as when one is deleted after its includer
// read it: they are still to be compared with their stamps and watched, or the
// includer would keep what it read and never hear of the header's return.
//
// Deliberately consults IncludesOf (this pass's fresh data), not every URI
// the index holds declarations for (which can still include a stale entry
// from a file's *previous* scan, before this pass's staleness
// reconciliation runs) -- using the latter would make an include-discovered
// file "sticky" forever once found once, even after nothing includes it
// anymore.
func (s *Server) scanIncludeDiscoveredFiles(ctx context.Context, discovered []workspace.SourceFile, stamps *readStamps) (extra, unread []workspace.SourceFile) {
	known := make(map[string]bool, len(discovered))
	for _, f := range discovered {
		known[pathToURI(f.LogicalPath)] = true
	}

	var reachable []string
	for uri := range known {
		reachable = append(reachable, s.index.IncludesOf(uri)...)
	}

	var candidates []string
	for _, uri := range reachable {
		if known[uri] {
			continue // e.g. two top-level files `include the same header
		}
		known[uri] = true
		candidates = append(candidates, uri)
	}

	// scanned[i] is candidates[i]'s path once it has been indexed and
	// failed[i] its path if it could not be read, "" otherwise, so the results
	// keep candidates' order however the workers interleave.
	scanned, failed := make([]string, len(candidates)), make([]string, len(candidates))
	forEachParallel(ctx, len(candidates), func(i int) {
		uri := candidates[i]
		path, err := uriToPath(uri)
		if err != nil {
			return
		}
		stamps.noteFile(workspace.SourceFile{LogicalPath: path, ResolvedPath: path})
		// Same "buffer text, but still re-scanned through SetFile"
		// treatment as buildIndex -- an `include d file can also be
		// directly open in the editor, and this pass's resolver/macro
		// config may have just changed.
		if s.scanOpenBuffer(uri) {
			scanned[i] = path
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			s.log.Warningf("indexing: could not read %s (discovered via `include): %s", path, err)
			stamps.noteFailed(path)
			failed[i] = path
			return
		}
		s.publishDiagnostics(s.index.SetFile(uri, string(data)))
		scanned[i] = path
	})

	for i := range candidates {
		if path := scanned[i]; path != "" {
			extra = append(extra, workspace.SourceFile{LogicalPath: path, ResolvedPath: path})
		}
		if path := failed[i]; path != "" {
			unread = append(unread, workspace.SourceFile{LogicalPath: path, ResolvedPath: path})
		}
	}
	return extra, unread
}

// scanOpenBuffer indexes an open document's live text, retrying if an edit
// landed while the scan was in flight.
//
// docs.Get and index.SetFile are each safe on their own but not atomic
// together, so a didChange arriving between them let a background pass
// write version N over the version N+1 the handler had already indexed.
// That showed up as a diagnostic or a goto-definition result reverting to
// the pre-keystroke state and staying there until the next keystroke.
// Re-reading after the write and repeating while the version has moved
// converges on the newest text without a lock, and so without serializing
// the worker pool that made background indexing parallel in the first
// place. Reports whether the document was open at all.
func (s *Server) scanOpenBuffer(uri string) bool {
	doc, open := s.docs.Get(document.URI(uri))
	if !open {
		return false
	}
	for {
		s.publishDiagnostics(s.index.SetFile(uri, doc.Text))
		latest, stillOpen := s.docs.Get(document.URI(uri))
		if !stillOpen || latest.Version == doc.Version {
			return true
		}
		doc = latest
	}
}

// removeStaleFiles drops index entries for every URI in prev that current
// no longer contains. An open editor buffer is authoritative regardless of
// what discovery finds (the same reasoning TextDocumentDidClose applies),
// so open documents are spared. Republishes an empty diagnostics list for
// each dropped URI, clearing any squiggles the client was still showing
// for a file no longer in the workspace.
func (s *Server) removeStaleFiles(prev, current map[string]bool) {
	for uri := range prev {
		if current[uri] {
			continue
		}
		if _, open := s.docs.Get(document.URI(uri)); open {
			continue
		}
		s.publishDiagnostics(s.index.RemoveFile(uri))
		s.log.Infof("dropped %s from the index (no longer referenced by the workspace)", uri)
	}
}

package lspserver

import (
	"context"
	"maps"
	"slices"
	"sync/atomic"
	"time"
)

// A discard can affect thousands of files. Keep it off the dispatcher and
// coalesce repeated discards while the worker waits for the workspace.
type discardWorker struct {
	pending map[string]bool // header URIs, guarded by Server.mu
	restore map[string]bool // other headers written by a scan, also guarded by mu
	cancel  context.CancelFunc
	done    chan struct{}
}

func (s *Server) cancelDiscardsLocked() {
	if w := s.discards; w != nil {
		w.cancel()
		s.discards = nil
	}
}

// Queue the header even if it has no dependents yet. A workspace reading
// may still be scanning one with the text that has just been discarded.
func (s *Server) queueDiscard(header string, touched ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdownReceived {
		return
	}
	if s.discards == nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.discards = &discardWorker{
			pending: make(map[string]bool), restore: make(map[string]bool),
			cancel: cancel, done: make(chan struct{}),
		}
		go s.runDiscards(ctx, s.discards)
	}
	s.discards.pending[header] = true
	for _, h := range touched {
		if h != header {
			s.discards.restore[h] = true
		}
	}
}

func (s *Server) runDiscards(ctx context.Context, w *discardWorker) {
	defer close(w.done)
	defer w.cancel()
	retry := false
	for {
		s.syncMu.Lock()
		s.mu.Lock()
		headers, restore := w.pending, w.restore
		w.restore = make(map[string]bool)
		w.pending = make(map[string]bool)
		s.mu.Unlock()
		if ctx.Err() == nil {
			s.beginIndexing()
			retry = s.reconcileDiscards(ctx, headers, restore, retry)
			s.endIndexing()
		}
		s.syncMu.Unlock()

		s.mu.Lock()
		if s.discards != w {
			s.mu.Unlock()
			return
		}
		if retry {
			maps.Copy(w.pending, headers)
			maps.Copy(w.restore, restore)
		}
		if len(w.pending) == 0 {
			s.discards = nil
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		if retry {
			// Give edits time to settle without holding up the watcher.
			select {
			case <-ctx.Done():
				return
			case <-time.After(defaultIncluderDebounce):
			}
		}
	}
}

// Dependents includes nested includes. Run the expensive secondary scans
// in parallel, then restore the first includers of every affected header.
func (s *Server) reconcileDiscards(ctx context.Context, headers, restore map[string]bool, retryFirst bool) bool {
	first, deps := map[string]bool{}, map[string]bool{}
	for h := range headers {
		if f, ok := s.index.UnitIncluder(h); ok {
			first[f] = retryFirst
		}
		for _, dep := range s.index.Dependents(h) {
			if dep != h {
				deps[dep] = true
			}
		}
	}
	for f := range first {
		delete(deps, f)
	}
	var retry atomic.Bool
	uris := slices.Collect(maps.Keys(deps))
	touched := make([][]string, len(uris))
	forEachParallel(ctx, len(uris), func(i int) {
		files, ok := s.scanDependent(ctx, uris[i], false, nil)
		if !ok {
			retry.Store(true)
		}
		touched[i] = files
	})
	for _, files := range touched {
		for _, h := range files {
			restore[h] = true
		}
	}
	for h := range restore {
		if f, ok := s.index.UnitIncluder(h); ok {
			first[f] = true
		}
	}
	// A first includer can itself write another shared header. Its owner
	// comes earlier in the unit, so a single backwards pass suffices. Keep
	// the header names for a retry in case an edit interrupts restoration.
	for _, f := range s.index.UnitFilesBackward() {
		if len(first) == 0 || ctx.Err() != nil {
			break
		}
		force, needed := first[f]
		if !needed {
			continue
		}
		delete(first, f)
		files, ok := s.scanDependent(ctx, f, force, nil)
		if !ok {
			retry.Store(true)
		}
		for _, h := range files {
			if owner, ok := s.index.UnitIncluder(h); ok && owner != f {
				first[owner] = true
				restore[h] = true
			}
		}
	}
	return retry.Load()
}

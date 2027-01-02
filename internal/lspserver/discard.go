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
func (s *Server) queueDiscard(header string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdownReceived {
		return
	}
	if s.discards == nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.discards = &discardWorker{pending: make(map[string]bool), cancel: cancel, done: make(chan struct{})}
		go s.runDiscards(ctx, s.discards)
	}
	s.discards.pending[header] = true
}

func (s *Server) runDiscards(ctx context.Context, w *discardWorker) {
	defer close(w.done)
	defer w.cancel()
	retry := false
	for {
		s.syncMu.Lock()
		s.mu.Lock()
		headers := w.pending
		w.pending = make(map[string]bool)
		s.mu.Unlock()
		if ctx.Err() == nil {
			s.beginIndexing()
			retry = s.reconcileDiscards(ctx, headers, retry)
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

// Dependents already includes nested includes. Scan each file at most
// once per batch, leaving the first includers until last so their scans
// supply the diagnostics for headers shared with other files.
func (s *Server) reconcileDiscards(ctx context.Context, headers map[string]bool, retryFirst bool) bool {
	first, deps := map[string]bool{}, map[string]bool{}
	for h := range headers {
		if f, ok := s.index.UnitIncluder(h); ok && f != h {
			first[f] = true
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
	var wrote, retry atomic.Bool
	scan := func(files map[string]bool, force bool) {
		uris := slices.Collect(maps.Keys(files))
		forEachParallel(ctx, len(uris), func(i int) {
			written, ok := s.scanDependent(ctx, uris[i], force, nil)
			if !ok {
				retry.Store(true)
			}
			if written {
				wrote.Store(true)
			}
		})
	}
	scan(deps, false)
	// A previous batch may have written shared entries but lost the
	// race to restore the first includer before an edit.
	scan(first, retryFirst || wrote.Load())
	return retry.Load()
}

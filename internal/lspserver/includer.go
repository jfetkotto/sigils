package lspserver

import (
	"context"
	"os"
	"time"

	"github.com/jfetkotto/sigils/internal/document"
)

// defaultIncluderDebounce is how long after the last edit to an included
// header its includer is scanned again. The includer is often a package the
// whole design imports, so scanning it reruns the semantic pass for much of
// the design: once typing pauses, not on every keystroke.
const defaultIncluderDebounce = 150 * time.Millisecond

// scheduleIncluder arranges for the file of the unit that includes uri, if uri
// is such a header, to be scanned again once edits to uri stop. The header's
// diagnostics come only from that scan, which reads the header where it is
// written (see sv.Index.SetFile), and the include resolver reads the header's
// open buffer, so they follow the edit. It is one file, the earliest
// includer, not every dependent: those catch up on save
// (cascadeReindexDependents) or when the edit is discarded (queueDiscard).
func (s *Server) scheduleIncluder(uri string) {
	includer, ok := s.index.UnitIncluder(uri)
	if !ok {
		return
	}
	if s.includerDebounce <= 0 {
		s.rescanFile(includer, uri)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdownReceived {
		return
	}
	if t := s.includerTimers[includer]; t != nil {
		t.Reset(s.includerDebounce)
		return
	}
	s.includerTimers[includer] = time.AfterFunc(s.includerDebounce, func() {
		s.mu.Lock()
		delete(s.includerTimers, includer)
		s.mu.Unlock()
		s.rescanFile(includer, uri)
		if done := s.includerDone; done != nil {
			done()
		}
	})
}

// rescanIncluder scans again, at once, the file of the unit that includes
// uri, dropping any rescan scheduleIncluder had waiting for it: after a
// header is opened or closed, when what the includer reads of it changes
// once rather than with each keystroke.
func (s *Server) rescanIncluder(uri string) []string {
	includer, ok := s.index.UnitIncluder(uri)
	if !ok {
		return nil
	}
	s.mu.Lock()
	if t := s.includerTimers[includer]; t != nil {
		t.Stop()
		delete(s.includerTimers, includer)
	}
	s.mu.Unlock()
	return s.rescanFile(includer, uri)
}

// The immediate scan and the edit timer cannot rely on syncMu. A watcher
// batch or an edit may have won the race since we read the file. Let the
// worker check the current includers again in that case.
func (s *Server) rescanFile(uri, header string) []string {
	gen := s.index.ASTGeneration()
	if first, ok := s.index.UnitIncluder(header); !ok || first != uri {
		return nil
	}
	touched, ok := s.scanDependent(context.Background(), uri, true, &gen)
	if !ok {
		s.queueDiscard(header)
	}
	return touched
}

// scanDependent reports which files it wrote and whether the inputs
// stayed current. The worker holds syncMu and can ignore unrelated writes
// to the index, but an editor may still change or reopen any input.
func (s *Server) scanDependent(ctx context.Context, uri string, force bool, gen *uint64) (touched []string, current bool) {
	rev := s.docs.Revision()
	text, open := s.currentText(uri)
	if !open {
		path, err := uriToPath(uri)
		if err != nil {
			return nil, true
		}
		data, err := os.ReadFile(path)
		if err != nil {
			s.log.Warningf("could not reread %s: %s", path, err)
			return nil, true
		}
		text = string(data)
	}
	if !force && s.index.ScanIsCurrent(uri, text) {
		return nil, s.docs.Revision() == rev
	}
	touched, ok := s.index.SetFileIf(uri, text, func(now uint64) bool {
		return ctx.Err() == nil && (gen == nil || now == *gen) && s.docs.Revision() == rev
	})
	if ok {
		s.publishDiagnostics(touched)
	}
	return touched, ok
}

// openText is the text of the open editor buffer for the file at path, for
// the include resolver.
func (s *Server) openText(path string) (string, bool) {
	doc, ok := s.docs.Get(document.URI(pathToURI(path)))
	if !ok {
		return "", false
	}
	return doc.Text, true
}

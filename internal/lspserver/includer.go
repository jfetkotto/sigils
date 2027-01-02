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
// (cascadeReindexDependents) or when the edit is discarded (rescanAfterDiscard).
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

// rescanAfterDiscard undoes an unsaved edit in every file that may have
// read it, even through another header. Leave the unit's first includer
// until last so its scan supplies the header's diagnostics.
func (s *Server) rescanAfterDiscard(uri string) {
	first, _ := s.index.UnitIncluder(uri)
	deps := s.index.Dependents(uri)
	forEachParallel(context.Background(), len(deps), func(i int) {
		if dep := deps[i]; dep != first && dep != uri {
			s.reindexURI(dep)
		}
	})
	s.rescanIncluder(uri)
}

// rescanIncluder scans again, at once, the file of the unit that includes
// uri, dropping any rescan scheduleIncluder had waiting for it: after a
// header is opened or closed, when what the includer reads of it changes
// once rather than with each keystroke.
func (s *Server) rescanIncluder(uri string) {
	includer, ok := s.index.UnitIncluder(uri)
	if !ok {
		return
	}
	s.mu.Lock()
	if t := s.includerTimers[includer]; t != nil {
		t.Stop()
		delete(s.includerTimers, includer)
	}
	s.mu.Unlock()
	s.rescanFile(includer, uri)
}

// rescanFile scans uri again from its open buffer, or from disk; header is
// the file whose change prompted it, for the log.
func (s *Server) rescanFile(uri, header string) {
	if s.scanOpenBuffer(uri) {
		return
	}
	path, err := uriToPath(uri)
	if err != nil {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		s.log.Warningf("could not reread %s, which includes %s: %s", path, header, err)
		return
	}
	s.publishDiagnostics(s.index.SetFile(uri, string(data)))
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

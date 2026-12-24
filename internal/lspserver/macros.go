package lspserver

import (
	"context"
	"os"
	"time"

	"github.com/jfetkotto/sigils/internal/document"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// defaultMacroDebounce is how long after the last change to a `define the
// files that follow are brought up to date: typing in one changes it with
// every key.
const defaultMacroDebounce = 500 * time.Millisecond

// shareMacros makes the design's own files one compilation unit for macros,
// or none of them if the workspace turned that off. Library and reference
// files are scanned on their own.
func (s *Server) shareMacros(discoverer workspace.Discoverer, files []workspace.SourceFile) {
	s.mu.Lock()
	carry := s.cfg.CarryMacrosEnabled()
	s.mu.Unlock()
	var uris []string
	paths := map[string]string{}
	if _, ok := discoverer.(workspace.FilelistProvider); ok && carry {
		for _, f := range files {
			if !f.Reference && !f.Library {
				uri := pathToURI(f.LogicalPath)
				uris = append(uris, uri)
				paths[uri] = f.ResolvedPath
			}
		}
	}
	s.index.SetUnit(uris, func(uri string) (string, bool) {
		if text, ok := s.currentText(uri); ok {
			return text, true
		}
		data, err := os.ReadFile(paths[uri])
		return string(data), err == nil
	})
}

// currentText is the text of an open document.
func (s *Server) currentText(uri string) (string, bool) {
	doc, open := s.docs.Get(document.URI(uri))
	return doc.Text, open
}

// scheduleMacros arranges for the files after a changed `define to be brought
// up to date once the changes stop.
func (s *Server) scheduleMacros() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdownReceived {
		return
	}
	if s.macroTimer == nil {
		s.macroTimer = time.AfterFunc(s.macroDebounce, s.refreshMacros)
		return
	}
	s.macroTimer.Reset(s.macroDebounce)
}

func (s *Server) refreshMacros() {
	if done := s.macroDone; done != nil {
		defer done()
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	stale := s.index.PropagateMacros(func(uri string) (string, bool) {
		if text, ok := s.currentText(uri); ok {
			return text, true
		}
		path, err := uriToPath(uri)
		if err != nil {
			return "", false
		}
		data, err := os.ReadFile(path)
		return string(data), err == nil
	})
	if len(stale) == 0 {
		return
	}
	forEachParallel(context.Background(), len(stale), func(i int) { s.reindexURI(stale[i]) })
	s.log.Infof("reindexed %d file(s) after a macro changed", len(stale))
}

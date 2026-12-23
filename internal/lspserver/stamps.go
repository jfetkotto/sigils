package lspserver

import (
	"context"
	"io/fs"
	"sync"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// readStamps records how each file stood on disk when one reading of the
// workspace first read it. Files are read before they are watched, since the
// watch needs to know which there are, and in a large workspace much can
// change in between: a file is compared with its stamp once it is watched
// (see changedSinceRead).
//
// Only the first stamp of a file is kept. A header is read by every file that
// includes it and then for itself, and if it changes part way through, the
// includers that read the older text are the ones left out of date.
//
// A nil *readStamps records nothing.
type readStamps struct {
	mu sync.RWMutex
	// first is keyed by the path as the workspace refers to the file, as an
	// include resolver does; a file that was not there has a nil entry.
	first map[string]fs.FileInfo
}

func newReadStamps() *readStamps {
	return &readStamps{first: make(map[string]fs.FileInfo)}
}

// note records that the file at path stood as info when it was about to be
// read. The stat has to come before the read, or a change between the two
// would be taken for the text read.
func (r *readStamps) note(path string, info fs.FileInfo) {
	if r == nil || r.noted(path) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.first[path]; !ok {
		r.first[path] = info
	}
}

func (r *readStamps) noted(path string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.first[path]
	return ok
}

// noteFile records how file stands now, unless a stamp of it is held already.
func (r *readStamps) noteFile(file workspace.SourceFile) {
	if r != nil && !r.noted(file.LogicalPath) {
		r.note(file.LogicalPath, workspace.StatOrNil(file.ResolvedPath))
	}
}

// changed reports whether file now differs from its stamp. It is false for a
// file with none, which the reading did not get to. A listed file, one that
// discovery found on disk, has changed if it was gone by the time it was
// stamped, even if it still is: the index may hold it from an earlier reading.
func (r *readStamps) changed(file workspace.SourceFile, listed bool) bool {
	r.mu.RLock()
	was, ok := r.first[file.LogicalPath]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	return listed && was == nil || !workspace.SameOnDisk(was, workspace.StatOrNil(file.ResolvedPath))
}

// changedSinceRead returns those of files that have changed on disk since the
// reading of found read them, and whether a filelist has. files holds found's
// files and then the headers they include. It is asked once they are all
// watched, so a change is either seen here or produces an event, and ends the
// recording. It is asked once for each reading, and only a filelist's change
// causes another, so a file that stays missing is not handled again and again.
func (s *Server) changedSinceRead(ctx context.Context, discoverer workspace.Discoverer, found discovery, files []workspace.SourceFile) ([]workspace.SourceFile, bool) {
	// A second initialize may have begun a reading with stamps of its own.
	s.includes.stamps.CompareAndSwap(found.stamps, nil)

	differs := make([]bool, len(files))
	forEachParallel(ctx, len(files), func(i int) { differs[i] = found.stamps.changed(files[i], i < len(found.files)) })
	var changed []workspace.SourceFile
	for i, file := range files {
		if differs[i] {
			changed = append(changed, file)
		}
	}
	checker, ok := discoverer.(workspace.FilelistChecker)
	return changed, ok && checker.FilelistsChanged()
}

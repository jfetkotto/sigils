package lspserver

import (
	"context"
	"io/fs"
	"sync"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// readStamps records how each file stood on disk when one reading of the
// workspace read it. Files are read before they are watched, since the watch
// needs to know which there are, and in a large workspace much can change in
// between: a file is compared with its stamp once it is watched (see
// changedSinceRead).
//
// A file may be read several times: for its macros and then for its scan, or by
// each file that includes it and then for itself. The first stamp is kept, and
// a read that finds the file otherwise, or fails, makes the file suspect: some
// scan read another text than the one there now, or none, even if the file is
// back as it was by the time it is compared.
//
// A nil *readStamps records nothing.
type readStamps struct {
	mu sync.RWMutex
	// first is keyed by the path as the workspace refers to the file, as an
	// include resolver does; a file that was not there has a nil entry.
	first   map[string]fs.FileInfo
	suspect map[string]bool
}

func newReadStamps() *readStamps {
	return &readStamps{first: make(map[string]fs.FileInfo), suspect: make(map[string]bool)}
}

// note records that the file at path stood as info when it was about to be
// read. The stat has to come before the read, or a change between the two
// would be taken for the text read.
func (r *readStamps) note(path string, info fs.FileInfo) {
	if r == nil {
		return
	}
	r.mu.RLock()
	was, noted := r.first[path]
	r.mu.RUnlock()
	if noted && workspace.SameOnDisk(was, info) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if was, noted = r.first[path]; !noted {
		r.first[path] = info
	} else if !workspace.SameOnDisk(was, info) {
		r.suspect[path] = true
	}
}

// noteFile records how file stands now, when it is about to be read.
func (r *readStamps) noteFile(file workspace.SourceFile) {
	if r != nil {
		r.note(file.LogicalPath, workspace.StatOrNil(file.ResolvedPath))
	}
}

// noteFailed records that the file at path could not be read.
func (r *readStamps) noteFailed(path string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.suspect[path] = true
}

// changed reports whether the index may not hold file as it is on disk now: it
// is suspect or differs from its stamp. It is false for a file with no stamp,
// which the reading did not get to.
func (r *readStamps) changed(file workspace.SourceFile) bool {
	r.mu.RLock()
	was, noted := r.first[file.LogicalPath]
	suspect := r.suspect[file.LogicalPath]
	r.mu.RUnlock()
	return suspect || noted && !workspace.SameOnDisk(was, workspace.StatOrNil(file.ResolvedPath))
}

// changedSinceRead returns those of files that have changed on disk since the
// reading of found read them, and whether a filelist has. It is asked once they
// are all watched, so a change is either seen here or produces an event, and
// ends the recording. It is asked once for each reading, and only a filelist's
// change causes another, so a file that stays missing is not handled again and
// again.
func (s *Server) changedSinceRead(ctx context.Context, discoverer workspace.Discoverer, found discovery, files []workspace.SourceFile) ([]workspace.SourceFile, bool) {
	// A second initialize may have begun a reading with stamps of its own.
	s.includes.stamps.CompareAndSwap(found.stamps, nil)

	differs := make([]bool, len(files))
	forEachParallel(ctx, len(files), func(i int) { differs[i] = found.stamps.changed(files[i]) })
	var changed []workspace.SourceFile
	for i, file := range files {
		if differs[i] {
			changed = append(changed, file)
		}
	}
	checker, ok := discoverer.(workspace.FilelistChecker)
	return changed, ok && checker.FilelistsChanged()
}

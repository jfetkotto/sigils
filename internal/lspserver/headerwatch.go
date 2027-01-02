package lspserver

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// reading is what one reading of the workspace leaves for watchFiles.
type reading struct {
	// missed reports the changes no event will come for (see
	// changedSinceRead).
	missed func() (files []workspace.SourceFile, filelist bool)
	// includeDirs is where every file's includes are looked for.
	includeDirs []string
	// known holds the URI of every file the workspace has. watchFiles adds the
	// headers it finds, so that the next reading drops those it does not find
	// again.
	known map[string]bool
	// Keep watching the previous files until rediscover can list their
	// replacements. A nil callback leaves discovery to the caller.
	rediscover func() bool
	// retry, if set, tries discovery again when the timer fires.
	// The interval grows on each attempt.
	retry      func() bool
	retryAfter *time.Duration
}

// includeChanges collects the files whose includes a scan changed. A scan may
// be anyone's, an edit's or the macro timer's as well as the watcher's own, and
// the header it is the first to reach has to be watched whoever that was. Only
// watchFiles can do so, so it is woken to take them.
type includeChanges struct {
	mu   sync.Mutex
	uris map[string]bool
	wake chan struct{} // holds one wake-up, so add never waits
}

func (c *includeChanges) add(uri string) {
	c.mu.Lock()
	if c.uris == nil {
		c.uris = make(map[string]bool)
	}
	c.uris[uri] = true
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *includeChanges) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	uris := slices.Collect(maps.Keys(c.uris))
	c.uris = nil
	return uris
}

// allIncludeDirs is the design's include directories and those of the
// reference files, which have their own.
func allIncludeDirs(design []string, files []workspace.SourceFile) []string {
	out := slices.Clone(design)
	seen := make(map[string]bool, len(design))
	for _, dir := range design {
		seen[dir] = true
	}
	var last []string
	for _, f := range files {
		if len(f.IncludeDirs) == 0 || len(last) == len(f.IncludeDirs) && &last[0] == &f.IncludeDirs[0] {
			continue // a reference filelist's files share one slice
		}
		last = f.IncludeDirs
		for _, dir := range last {
			if !seen[dir] {
				seen[dir] = true
				out = append(out, dir)
			}
		}
	}
	return out
}

// headerWatch looks for the headers of includes that did not resolve. The
// directories they may appear in are watched only once there is such an
// include: a design may have hundreds of include directories, and on macOS and
// the BSDs a watched directory costs a file descriptor for each file in it.
type headerWatch struct {
	s           *Server
	includeDirs []string
	// looked holds the paths looked at already. Their directories are watched,
	// so an event tells of a file that appears later, and a header that stays
	// missing is looked for once.
	looked map[string]bool
}

// look has watch called with each directory that a header not looked for yet
// may appear in, then adds to found the files whose include has a file to
// resolve to. The check follows the watch, so a header that appears at any time
// is seen by one of them.
func (h *headerWatch) look(ctx context.Context, watch func(dir string), found map[string]bool) {
	type want struct{ included, dir string }
	missers := make(map[want][]string)
	for uri, misses := range h.s.index.Misses() {
		for _, m := range misses {
			if from, err := uriToPath(m.From); err == nil {
				w := want{m.Included, filepath.Dir(from)}
				missers[w] = append(missers[w], uri)
			}
		}
	}
	if len(missers) == 0 {
		return
	}
	var paths []string
	wantedBy := make(map[string][]string) // by path
	for w, uris := range missers {
		for _, path := range includeCandidates(w.included, filepath.Join(w.dir, "x"), h.includeDirs) {
			if h.looked[path] {
				continue
			}
			if _, ok := wantedBy[path]; !ok {
				paths = append(paths, path)
			}
			wantedBy[path] = append(wantedBy[path], uris...)
		}
	}
	exists := make(map[string]bool)
	for _, path := range paths {
		h.looked[path] = true
		dir := filepath.Dir(path)
		if _, ok := exists[dir]; ok {
			continue
		}
		info := workspace.StatOrNil(dir)
		exists[dir] = info != nil && info.IsDir()
		if exists[dir] {
			watch(dir)
		}
	}
	paths = slices.DeleteFunc(paths, func(path string) bool { return !exists[filepath.Dir(path)] })
	hit := make([]bool, len(paths))
	forEachParallel(ctx, len(paths), func(i int) {
		info := workspace.StatOrNil(paths[i])
		hit[i] = info != nil && !info.IsDir()
	})
	for i, path := range paths {
		if hit[i] {
			for _, uri := range wantedBy[path] {
				found[uri] = true
			}
		}
	}
}

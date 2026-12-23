package lspserver

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jfetkotto/sigils/internal/sv"
)

// resolutionTTL is how long the place an include was found is trusted before
// the search runs again, so a header added earlier in the search order is
// noticed.
const resolutionTTL = 30 * time.Second

// includeCache keeps what the resolvers learn, shared by all of them: where
// each include was found (so an edit does not try every include directory
// again), and the text of each header, which is read again only when its size
// or modification time changes. It is safe for concurrent use.
type includeCache struct {
	mu       sync.RWMutex
	resolved map[includeKey]foundInclude
	files    map[string]cachedFile
	// stamps, if set, is told of each header read, for the reading of the
	// workspace now running.
	stamps atomic.Pointer[readStamps]

	// Replaced in tests.
	now      func() time.Time
	stat     func(string) (fs.FileInfo, error)
	readFile func(string) ([]byte, error)
}

type includeKey struct{ included, dir string }

type foundInclude struct {
	path string
	at   time.Time
}

type cachedFile struct {
	size int64
	mod  time.Time
	text string
}

func newIncludeCache() *includeCache {
	return &includeCache{
		resolved: make(map[includeKey]foundInclude),
		files:    make(map[string]cachedFile),
		now:      time.Now,
		stat:     os.Stat,
		readFile: os.ReadFile,
	}
}

// Invalidate forgets where includes were found, as when a file appears or
// goes. The headers' text is still checked against the disk on every use.
func (c *includeCache) Invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.resolved)
	c.mu.Unlock()
}

// lookup returns where the include for key was found, if that was recently.
func (c *includeCache) lookup(key includeKey) (path string, ok bool) {
	c.mu.RLock()
	f, found := c.resolved[key]
	c.mu.RUnlock()
	if !found || c.now().Sub(f.at) > resolutionTTL {
		return "", false
	}
	return f.path, true
}

// remember records that key was found at path.
func (c *includeCache) remember(key includeKey, path string) {
	c.mu.Lock()
	c.resolved[key] = foundInclude{path: path, at: c.now()}
	c.mu.Unlock()
}

// read returns the text of path, from the cache if its size and modification
// time are as they were.
func (c *includeCache) read(path string) (string, error) {
	info, err := c.stat(path)
	if err != nil {
		return "", err
	}
	c.stamps.Load().note(path, info)
	c.mu.RLock()
	f, ok := c.files[path]
	c.mu.RUnlock()
	if ok && f.size == info.Size() && f.mod.Equal(info.ModTime()) {
		return f.text, nil
	}
	data, err := c.readFile(path)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.files[path] = cachedFile{size: info.Size(), mod: info.ModTime(), text: string(data)}
	c.mu.Unlock()
	return string(data), nil
}

// includeResolver resolves an `include d path by trying, in order: the
// directory of the file that referenced it, then each of incdirs (from
// the workspace's captured +incdir+ entries -- see
// workspace.FilelistDiscoverer.IncludeDirs) -- matching how a real SV
// compiler/simulator resolves includes. It implements sv.IncludeResolver,
// tracking every path it successfully resolved so the caller can record a
// dependency-graph entry once the scan that used it finishes.
//
// A fresh instance is required per scan call: resolved (and seen, its
// dedup set) accumulate across the instance's own lifetime, with no
// synchronization, so sharing one instance across concurrent scans (the
// parallel indexing worker pool runs many at once) would both race and
// conflate unrelated files' dependency sets. newBufferedIncludeResolverFactory
// exists specifically so callers can't accidentally share one.
type includeResolver struct {
	incdirs  []string
	resolved []string
	seen     map[string]bool
	cache    *includeCache              // nil: no caching
	memo     map[includeKey]memoInclude // what this scan has already resolved
	texts    map[string]string          // the header at each path, as this scan read it
	// open, if set, gives a header's open editor buffer by path, read in
	// place of the file on disk.
	open func(path string) (string, bool)
}

type memoInclude struct{ uri, text string }

// read returns the text of the header at path, checking it on disk once per
// scan however many places include it.
func (r *includeResolver) read(path string) (string, error) {
	if text, ok := r.texts[path]; ok {
		return text, nil
	}
	if r.open != nil {
		// Never put in the cache: the buffer is not what is on disk.
		if text, ok := r.open(path); ok {
			if r.texts == nil {
				r.texts = make(map[string]string)
			}
			r.texts[path] = text
			return text, nil
		}
	}
	if r.cache == nil {
		data, err := os.ReadFile(path)
		return string(data), err
	}
	if text, ok := r.texts[path]; ok {
		return text, nil
	}
	text, err := r.cache.read(path)
	if err == nil {
		if r.texts == nil {
			r.texts = make(map[string]string)
		}
		r.texts[path] = text
	}
	return text, err
}

// newBufferedIncludeResolverFactory returns a sv.ResolverFactory that builds a
// fresh includeResolver, configured with incdirs, on every call. Its resolvers
// read a header from its open editor buffer when it has one (open reports the
// buffer's text by path), as the server reads every other file:
// the includer of a header being edited then sees the edit, which is how the
// header's diagnostics stay live (see Server.rescanIncluder).
func newBufferedIncludeResolverFactory(incdirs []string, cache *includeCache, open func(path string) (string, bool)) sv.ResolverFactory {
	// incdirs is shared read-only across every resolver instance the
	// factory produces -- safe, since nothing ever mutates it after the
	// factory is built (a workspace rebuild replaces the factory itself,
	// via a fresh call to this function, rather than mutating incdirs in
	// place).
	dirs := slices.Clone(incdirs)
	return func() sv.IncludeResolver {
		return &includeResolver{incdirs: dirs, seen: make(map[string]bool), cache: cache, open: open}
	}
}

// Resolve implements preprocessor.IncludeResolver (and so sv.IncludeResolver).
// includedPath is the path as written in an include directive's source
// text; fromFile is the URI of the file that referenced it -- the same URI form
// used everywhere else in this package (see uriToPath/pathToURI), since
// svparse tags every token's File with whatever path string the root scan
// call passed in, and that tag is what reaches fromFile here for a nested
// include.
func (r *includeResolver) Resolve(includedPath, fromFile string) (text, resolvedPath string, err error) {
	fromPath, err := uriToPath(fromFile)
	if err != nil {
		return "", "", fmt.Errorf("could not resolve %q: including file %q is not a file:// URI: %w", includedPath, fromFile, err)
	}

	key := includeKey{includedPath, filepath.Dir(fromPath)}
	if m, ok := r.memo[key]; ok {
		// A header is included many times in one scan, by the files it
		// includes in turn: it is looked for once, and read the same each time.
		return m.text, m.uri, nil
	}
	if r.cache != nil {
		if path, ok := r.cache.lookup(key); ok {
			if text, err := r.read(path); err == nil {
				uri := r.note(path)
				r.remember(key, uri, text)
				return text, uri, nil
			}
		}
	}

	candidates := includeCandidates(includedPath, fromPath, r.incdirs)
	for _, candidate := range candidates {
		text, readErr := r.read(candidate)
		if readErr != nil {
			continue
		}

		// candidate (the as-written/as-joined path), not its symlink-
		// resolved form, becomes the URI -- matching every other Index key
		// in sigils, which is always pathToURI(SourceFile.LogicalPath), the
		// same "as referenced" form an editor's didOpen/didChange would
		// report. Resolving here would put an `include d file's Index
		// entry in a different URI "namespace" than the one it'd land in
		// if it were also opened directly or discovered via the normal
		// filelist walk, splitting one real file into two Index entries
		// on a workspace that references it through a symlink -- exactly
		// the layout this project targets. os.ReadFile above already
		// follows symlinks transparently for the actual read; nothing
		// else here needs the resolved form.
		if r.cache != nil {
			r.cache.remember(key, candidate)
		}
		uri := r.note(candidate)
		r.remember(key, uri, text)
		return text, uri, nil
	}

	return "", "", fmt.Errorf("could not find %q (tried: %v)", includedPath, candidates)
}

// includeCandidates returns the paths an `include of includedPath written in
// the file at fromPath is looked for at, in order.
func includeCandidates(includedPath, fromPath string, incdirs []string) []string {
	if filepath.IsAbs(includedPath) {
		return []string{includedPath}
	}
	candidates := make([]string, 0, 1+len(incdirs))
	candidates = append(candidates, filepath.Join(filepath.Dir(fromPath), includedPath))
	for _, dir := range incdirs {
		candidates = append(candidates, filepath.Join(dir, includedPath))
	}
	return candidates
}

func (r *includeResolver) remember(key includeKey, uri, text string) {
	if r.cache == nil {
		return
	}
	if r.memo == nil {
		r.memo = make(map[includeKey]memoInclude)
	}
	r.memo[key] = memoInclude{uri, text}
}

// note records candidate as resolved by this instance, once, and returns its URI.
func (r *includeResolver) note(candidate string) string {
	uri := pathToURI(candidate)
	if !r.seen[uri] {
		r.seen[uri] = true
		r.resolved = append(r.resolved, uri)
	}
	return uri
}

// Resolved implements sv.IncludeResolver.
func (r *includeResolver) Resolved() []string {
	return slices.Clone(r.resolved)
}

package sv

import (
	"path"
	"path/filepath"
	"strings"
)

// IncludeMiss is an `include that did not resolve: the name as written, and
// the URI of the file it is written in.
type IncludeMiss struct{ Included, From string }

// mayNameFile reports whether an included name can be a file's. One that is
// still being typed may end in a separator or "..", which only names a
// directory: looking for it would have that directory watched.
func mayNameFile(name string) bool {
	name = filepath.ToSlash(name)
	last := name[strings.LastIndex(name, "/")+1:]
	return last != "" && last != "." && last != ".."
}

// missKey is what missedBy files a name under: its last element, in one case
// because some filesystems (macOS by default) find a file by either.
func missKey(name string) string {
	return strings.ToLower(path.Base(filepath.ToSlash(name)))
}

// recordMissesLocked replaces what uri's scan could not include with the
// failures among reads. An unresolved include is in no dependency list, as
// there is no file to list, so without this nothing would connect uri to the
// header once it appears.
func (ix *Index) recordMissesLocked(uri string, reads []includeRead) {
	for _, m := range ix.misses[uri] {
		key := missKey(m.Included)
		delete(ix.missedBy[key], uri)
		if len(ix.missedBy[key]) == 0 {
			delete(ix.missedBy, key)
		}
	}
	delete(ix.misses, uri)
	seen := map[IncludeMiss]bool{}
	for _, read := range reads {
		m := IncludeMiss{read.included, read.from}
		if read.err == "" || seen[m] || !mayNameFile(m.Included) {
			continue
		}
		seen[m] = true
		ix.misses[uri] = append(ix.misses[uri], m)
		key := missKey(m.Included)
		if ix.missedBy[key] == nil {
			ix.missedBy[key] = map[string]bool{}
		}
		ix.missedBy[key][uri] = true
	}
}

// OnIncludes sets f to be called after each scan that changed the includes of
// the file it scanned, resolved or not, whoever asked for the scan. It is
// called with no lock held, on the goroutine that called SetFile.
func (ix *Index) OnIncludes(f func(uri string)) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.onIncludes = f
}

// MissedBy returns the files whose last scan could not resolve an `include
// that the file at path may satisfy, going by its name alone: the files to scan
// again when it appears. It takes a path and not a URI, which may write the name
// otherwise than an include does.
func (ix *Index) MissedBy(path string) []string {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	if len(ix.missedBy) == 0 {
		return nil
	}
	return sortedKeys(ix.missedBy[missKey(path)])
}

// Misses returns the unresolved includes of every file's last scan, by file,
// but for those that cannot name a file.
func (ix *Index) Misses() map[string][]IncludeMiss {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	out := make(map[string][]IncludeMiss, len(ix.misses))
	for uri, misses := range ix.misses {
		out[uri] = misses // replaced whole by a later scan, never changed
	}
	return out
}

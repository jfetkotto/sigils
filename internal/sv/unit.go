package sv

import (
	"iter"
	"maps"
	"runtime"
	"slices"

	"github.com/jfetkotto/svparse/v2/preprocessor"
)

// The design's source files make one compilation unit for macros, as a
// compiler reads the files of one command line: a `define holds in the files
// after it (LRM 3.12.1, 22.5.1). A file is still scanned on its own, from the
// definitions the file before it left, so the index keeps those for each file
// and brings the later ones up to date when an edit changes what a file leaves.

type unit struct {
	files []string // in filelist order
	state map[string]*unitFile
	// stale holds, by the index of the file they first reach, the names whose
	// definitions have changed since the files from there on were last worked
	// out.
	stale map[int][]string
}

type unitFile struct {
	index int
	// start is what the file is scanned from, nil for one that begins the unit
	// (and so has only the +define+ macros); end is what it leaves.
	start, end *preprocessor.Macros
	effect
	// included is set once some file has `include d this one, which must then
	// not start from its own definitions: its include guard would leave it
	// empty. It stays set; where nothing includes it now, there is nothing of
	// its own to take away.
	included bool
}

// effect is what preprocessing a file depended on and did: refs are the names
// it looked up, writes those it defined or undefined, both in order, and
// cleared is set if it removed every definition. Only a change to one of refs
// can change what the file means.
type effect struct {
	refs, writes []string
	cleared      bool
}

func (f *unitFile) startFrom(uri string, carried *preprocessor.Macros) *preprocessor.Macros {
	if f.included {
		return carried.WithoutFile(uri)
	}
	return carried
}

// mark records that names changed before the file at index i, and reports
// whether there are files there to be told.
func (u *unit) mark(i int, names []string) bool {
	if i >= len(u.files) || len(names) == 0 {
		return false
	}
	u.stale[i] = union(u.stale[i], names)
	return true
}

// noteIncludes records that the file at uri includes deps.
func (u *unit) noteIncludes(uri string, deps []string) {
	for _, d := range deps {
		if f, ok := u.state[d]; ok && d != uri {
			f.included = true
		}
	}
}

// union merges ordered lists of names.
func union(lists ...[]string) []string {
	out := slices.Concat(lists...)
	slices.Sort(out)
	return slices.Compact(out)
}

// SetUnit makes uris, in order, the design's compilation unit, preprocessing
// them to find what each starts from; SetFile then scans each from that. read
// returns a file's text and is called from several goroutines. Call it after
// the include resolver and initial macros are set, and before the files are
// scanned. With no uris, every file is scanned on its own again.
func (ix *Index) SetUnit(uris []string, read func(uri string) (string, bool)) {
	ix.propagating.Lock()
	defer ix.propagating.Unlock()
	var u *unit
	if len(uris) > 0 {
		u = &unit{files: slices.Clone(uris), state: make(map[string]*unitFile, len(uris)), stale: map[int][]string{}}
		factory, initial := ix.scanConfig()
		for i, uri := range u.files {
			u.state[uri] = &unitFile{index: i}
		}
		var carried *preprocessor.Macros
		i := 0
		for next := range readAhead(u.files, 4*runtime.GOMAXPROCS(0), read) {
			uri, src := u.files[i], <-next
			f := u.state[uri]
			f.start = f.startFrom(uri, carried)
			f.end = f.start
			if src.ok {
				var deps []string
				f.end, f.effect, deps = preprocessMacros(uri, src.text, factory, initial, f.start)
				u.noteIncludes(uri, deps)
			} else if f.start == nil {
				f.end = initialSet(uri, initial)
			}
			carried = f.end
			i++
		}
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.unit = u
	ix.settings++
}

type source struct {
	text string
	ok   bool
}

// readAhead reads files concurrently, about n at a time, and delivers them in
// order.
func readAhead(uris []string, n int, read func(string) (string, bool)) <-chan chan source {
	out := make(chan chan source, n)
	go func() {
		defer close(out)
		for _, uri := range uris {
			next := make(chan source, 1)
			out <- next
			go func() {
				text, ok := read(uri)
				next <- source{text, ok}
			}()
		}
	}()
	return out
}

func (ix *Index) scanConfig() (ResolverFactory, map[string]string) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return ix.resolverFactory, ix.initialMacros
}

// preprocessMacros preprocesses a file for what it does to the definitions:
// what it leaves, its effect and the files it included.
func preprocessMacros(uri, text string, factory ResolverFactory, initial map[string]string, start *preprocessor.Macros) (end *preprocessor.Macros, did effect, deps []string) {
	var resolver IncludeResolver
	if factory != nil {
		resolver = factory()
	}
	res := preprocessor.PreprocessDetailed(uri, text, resolver,
		preprocessor.Options{InitialMacros: initial, Macros: start, RecordReferences: true})
	if resolver != nil {
		deps = resolver.Resolved()
	}
	return res.Macros, effect{res.References, res.Written, res.Cleared}, deps
}

// initialSet is what the first file of a unit leaves when it is not there: the
// +define+ macros, as an empty file would. A nil set in their place would say
// that nothing is defined, to a comparison and to the files after it.
func initialSet(uri string, initial map[string]string) *preprocessor.Macros {
	end, _, _ := preprocessMacros(uri, "", nil, initial, nil)
	return end
}

// differences are the names, among those that could, on which what a file now
// leaves differs from what it left before. Only a file that cleared the
// definitions needs the two sets compared whole.
func differences(end, old *preprocessor.Macros, now, before effect, changed []string) []string {
	if now.cleared || before.cleared {
		return end.Changed(old)
	}
	return end.Differ(old, union(changed, now.writes, before.writes))
}

// OnStaleMacros has f called, outside the index's lock, after a change leaves
// files starting from out-of-date definitions; PropagateMacros brings them up
// to date.
func (ix *Index) OnStaleMacros(f func()) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.onStale = f
}

// unitStart is what SetFile scans uri from, and whether it is in the unit.
//
// A header that is not listed in the unit but that a file of the unit
// includes is scanned from what its includer leaves, less the header's own
// definitions (so its include guard does not empty it). Its text is read
// where the includer's macros hold, often inside a package that first
// includes the header defining them, and scanned from nothing it would
// report every such macro as unknown, over the right diagnostics its
// includer's scan gave it. What the includer leaves is a stand-in for what
// held at the `include line; the lowest includer in the unit is used, so
// the choice does not depend on scan order.
//
// For such a header, base is the includer's end and header is set: the
// caller takes the header's own definitions out with WithoutFile. base itself
// is returned so the caller can tell, by identity, whether it moved during a
// scan; WithoutFile makes a new set each time.
func (ix *Index) unitStartLocked(uri string) (base *preprocessor.Macros, header, inUnit bool) {
	if ix.unit == nil {
		return nil, false, false
	}
	if f, ok := ix.unit.state[uri]; ok {
		return f.start, false, true
	}
	includer := ix.unitIncluderLocked(uri)
	if includer == nil {
		return nil, false, false
	}
	return includer.end, true, true
}

// unitIncluderLocked is the earliest file of the unit that includes uri, a
// file not itself in the unit, or nil if none does.
func (ix *Index) unitIncluderLocked(uri string) *unitFile {
	if ix.unit == nil {
		return nil
	}
	if _, ok := ix.unit.state[uri]; ok {
		return nil
	}
	var includer *unitFile
	for by := range ix.dependedOnBy[uri] {
		if f, ok := ix.unit.state[by]; ok && (includer == nil || f.index < includer.index) {
			includer = f
		}
	}
	return includer
}

// UnitFilesBackward lets a batch restore shared headers in reverse filelist
// order, so that the earliest includer writes each header last. SetUnit
// replaces the slice and never changes it after it has been installed.
func (ix *Index) UnitFilesBackward() iter.Seq2[int, string] {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	var files []string
	if ix.unit != nil {
		files = ix.unit.files
	}
	return slices.Backward(files)
}

// UnitIncluder is the earliest file of the unit that includes uri, a header
// not itself in the unit: the file whose scan reads the header's text in
// place, and so gives it its diagnostics. An edit to the header is shown by
// scanning this file again.
func (ix *Index) UnitIncluder(uri string) (string, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	f := ix.unitIncluderLocked(uri)
	if f == nil {
		return "", false
	}
	return ix.unit.files[f.index], true
}

// leaveLocked records what a scan of uri, a file of the unit, did, and reports
// whether later files must now start differently.
func (ix *Index) leaveLocked(uri string, end *preprocessor.Macros, did effect, includes []string) bool {
	if ix.unit == nil {
		return false
	}
	f, ok := ix.unit.state[uri]
	if !ok {
		return false
	}
	ix.unit.noteIncludes(uri, includes)
	var changed []string
	if end != f.end {
		changed = differences(end, f.end, did, f.effect, nil)
	}
	f.effect = did
	if len(changed) == 0 {
		return false // keeping the old set, which the later files share
	}
	f.end = end
	return ix.unit.mark(f.index+1, changed)
}

// PropagateMacros brings the files after a changed definition up to date, and
// returns those whose meaning may have changed, for the caller to scan again.
// It reads only the files that use a changed name, and costs the number of
// changes for each of the others, however many macros there are.
func (ix *Index) PropagateMacros(read func(uri string) (string, bool)) []string {
	ix.propagating.Lock()
	defer ix.propagating.Unlock()
	factory, initial := ix.scanConfig()

	ix.mu.Lock()
	u := ix.unit
	if u == nil || len(u.stale) == 0 {
		ix.mu.Unlock()
		return nil
	}
	stale := u.stale
	u.stale = map[int][]string{}
	marks := slices.Sorted(maps.Keys(stale))
	lo, hi := marks[0], marks[len(marks)-1]
	carried := u.state[u.files[lo-1]].end // a mark is never on the first file
	ix.mu.Unlock()

	var rescan, changed []string
	for i := lo; i < len(u.files); i++ {
		changed = union(changed, stale[i])
		if len(changed) == 0 && i >= hi {
			break // this file and all after it are as they were
		}
		uri := u.files[i]
		ix.mu.RLock()
		f := u.state[uri]
		oldEnd, before := f.end, f.effect
		ix.mu.RUnlock()
		if len(changed) == 0 {
			carried = oldEnd
			continue
		}

		ix.mu.RLock()
		start := f.startFrom(uri, carried)
		ix.mu.RUnlock()
		used := intersects(changed, before.refs)
		now := before
		var end *preprocessor.Macros
		var includes []string
		if used || before.cleared {
			if text, ok := read(uri); ok {
				end, now, includes = preprocessMacros(uri, text, factory, initial, start)
				used = used || intersects(changed, now.refs)
			}
		}
		if end == nil {
			// Nothing the file looked at differs, so it does what it did:
			// to the new set.
			end = start.Update(oldEnd, before.writes)
		}
		changed = differences(end, oldEnd, now, before, changed)
		ix.mu.Lock()
		f.start, f.end, f.effect = start, end, now
		u.noteIncludes(uri, includes)
		ix.mu.Unlock()
		carried = end
		if used {
			rescan = append(rescan, uri)
		}
	}
	return rescan
}

// intersects reports whether two ordered lists share a name.
func intersects(a, b []string) bool {
	for len(a) > 0 && len(b) > 0 {
		switch {
		case a[0] < b[0]:
			a = a[1:]
		case a[0] > b[0]:
			b = b[1:]
		default:
			return true
		}
	}
	return false
}

// forgetMacrosLocked takes a removed file's definitions out of the unit,
// keeping its place in case it comes back.
func (ix *Index) forgetMacrosLocked(uri string) bool {
	if ix.unit == nil {
		return false
	}
	f, ok := ix.unit.state[uri]
	if !ok {
		return false
	}
	// Its effect goes even if it changed nothing, having defined a name as it
	// was defined already: PropagateMacros would define it again from here once
	// the earlier definition had gone.
	end, did := f.end, f.effect
	f.end, f.effect = f.start, effect{}
	if end == f.start {
		return false
	}
	if f.start == nil {
		f.end = initialSet(uri, ix.initialMacros)
	}
	changed := differences(f.end, end, effect{}, did, nil)
	return ix.unit.mark(f.index+1, changed)
}

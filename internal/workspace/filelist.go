package workspace

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// filelistExtensions mark a filelist entry as a reference to another
// filelist to expand recursively, rather than a source file. Everything
// else -- after the VCS/EDA-style flag handling in expand -- is a source
// file entry.
var filelistExtensions = map[string]bool{
	".f":   true,
	".fl":  true,
	".lst": true,
}

// maxFilelistLine is the longest filelist line expand will read. bufio's
// default of 64 KiB is within reach of a generated filelist or a long
// +define+ list, and a longer line stopped the scan there, silently
// dropping everything after it but for a log warning.
const maxFilelistLine = 1 << 20

// FilelistDiscoverer resolves the recursive filelist-of-filelists
// structure rooted at Config.Filelists. It is symlink-aware:
// SourceFile.ResolvedPath always points at the real underlying file, even
// when a repo folder in the workspace is a symlink into a read-only
// network-cached checkout, while LogicalPath keeps the path as referenced
// in the workspace (the form an editor would report for an open file).
type FilelistDiscoverer struct {
	root Root
	cfg  Config
	warn func(string)

	mu          sync.Mutex
	read        []readFilelist      // what the last Files() call read: every filelist, and each source file named that was not there
	differed    map[string]sighting // the files the last FilelistsChanged call found to differ, by name
	texts       map[string]filelistText
	includeDirs []string          // +incdir+ directories captured during the last Files() call, in first-seen order
	defines     map[string]string // +define+ names captured during the last Files() call ("" value = defined with no replacement text)
}

// NewFilelistDiscoverer builds a Discoverer that expands cfg.Filelists
// (each a path relative to root.Path) recursively. warn, if non-nil, is
// called with a human-readable message for non-fatal problems (a missing
// or cyclic filelist reference, an unreadable source file) so discovery
// can keep going rather than fail outright -- a single bad reference in a
// large workspace shouldn't take down the whole index.
func NewFilelistDiscoverer(root Root, cfg Config, warn func(string)) *FilelistDiscoverer {
	return &FilelistDiscoverer{root: root, cfg: cfg, warn: warn}
}

// Roots returns the single workspace root the discoverer was built for.
func (d *FilelistDiscoverer) Roots(ctx context.Context) ([]Root, error) {
	return []Root{d.root}, nil
}

// Files expands the configured filelists under root and returns every
// source file they reach, deduplicated by resolved path. It also captures
// the filelists visited and the +incdir+ and +define+ entries seen, for
// VisitedFilelists, IncludeDirs and Defines.
//
// A cancelled ctx stops the walk between filelist lines and returns
// ctx.Err(), leaving what the previous call captured in place.
func (d *FilelistDiscoverer) Files(ctx context.Context, root Root) ([]SourceFile, error) {
	texts := make(map[string]filelistText) // shared by every walk; a filelist nothing names any more is forgotten
	st := newDiscoveryState(texts)
	for _, rel := range d.cfg.Filelists {
		d.expand(ctx, filepath.Join(root.Path, rel), st)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	files, read := st.files, st.read

	// Each reference filelist is walked with a state of its own, so its
	// defines and include directories stay with its files. A file the main
	// view already has, or an earlier reference filelist reached, is not
	// added again.
	seen := maps.Clone(st.seenSources)
	for _, rel := range d.cfg.ReferenceFilelists {
		ref := newDiscoveryState(texts)
		d.expand(ctx, filepath.Join(root.Path, rel), ref)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		read = append(read, ref.read...)
		for _, f := range ref.files {
			if seen[f.ResolvedPath] {
				continue
			}
			seen[f.ResolvedPath] = true
			f.Reference, f.Defines, f.IncludeDirs = true, ref.defines, ref.includeDirs
			files = append(files, f)
		}
	}

	d.mu.Lock()
	d.read = read
	d.texts = texts
	d.includeDirs = st.includeDirs
	d.defines = st.defines
	d.mu.Unlock()

	return files, nil
}

func newDiscoveryState(texts map[string]filelistText) *discoveryState {
	return &discoveryState{
		seenFilelists:   make(map[string]bool),
		seenSources:     make(map[string]bool),
		seenIncludeDirs: make(map[string]bool),
		defines:         make(map[string]string),
		texts:           texts,
	}
}

// IncludeDirs returns the +incdir+ directories captured during the last
// Files() call, in first-seen order across the recursive filelist walk.
func (d *FilelistDiscoverer) IncludeDirs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.includeDirs)
}

// Defines returns the +define+ names (and, where given, values) captured
// during the last Files() call. A value of "" means the name was defined
// with no replacement text ("+define+FOO", as opposed to "+define+FOO=1").
func (d *FilelistDiscoverer) Defines() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.defines)
}

// discoveryState accumulates everything one Files() call discovers across
// its recursive expand calls -- bundled into one struct rather than passed
// as several separate parameters, since expand threads
// +incdir+/+define+ capture through alongside the file/filelist dedup sets.
type discoveryState struct {
	seenFilelists   map[string]bool
	read            []readFilelist
	seenSources     map[string]bool
	seenIncludeDirs map[string]bool
	includeDirs     []string
	defines         map[string]string
	files           []SourceFile
	texts           map[string]filelistText // by path as referenced
}

// filelistText is what a filelist last held. When one cannot be read, as while
// a branch switch or a generator replaces it, its files are still taken from
// here: without them the whole design it lists would leave the index. A
// filelist that is no longer named by another is not asked for, so its files
// do leave. kept says the text was used so, and that the user has been told.
type filelistText struct {
	data []byte
	kept bool
}

// VisitedFilelists returns the resolved paths of every filelist the last
// Files() call reached (implements workspace.FilelistProvider), so a caller can
// watch them for changes and trigger a rescan. One that was not there is
// included, as is a source file that was not: a rescan is due when it appears.
func (d *FilelistDiscoverer) VisitedFilelists() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	seen := make(map[string]bool, len(d.read))
	var visited []string
	for _, r := range d.read {
		for _, path := range r.watch {
			if !seen[path] {
				seen[path] = true
				visited = append(visited, path)
			}
		}
	}
	return visited
}

// readFilelist is how the filelist named by a path stood on disk just before it
// was read, or a nil info if it was not there to be read, whatever a stat had
// said. One that is there but cannot be read has its stat.
//
// It is compared by looking up the same name in the same way (see lookUp), not
// by any path worked out from it: that may be another file, which would look
// changed after every reading.
type readFilelist struct {
	name  string
	info  fs.FileInfo
	watch []string // where a change to it shows
	// unreadable marks a filelist that reading failed for another reason than
	// its absence.
	unreadable bool
}

// FilelistsUnreadable implements FilelistChecker.
func (d *FilelistDiscoverer) FilelistsUnreadable() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.ContainsFunc(d.read, func(r readFilelist) bool { return r.unreadable })
}

// FilelistReadable implements FilelistChecker.
func (d *FilelistDiscoverer) FilelistReadable() bool {
	d.mu.Lock()
	read := d.read
	d.mu.Unlock()
	return slices.ContainsFunc(read, func(r readFilelist) bool {
		if !r.unreadable {
			return false
		}
		_, err := os.ReadFile(r.name)
		return err == nil
	})
}

// lookUp resolves path as the operating system does when it opens it, so a ".."
// after a symlink leaves the link's target and one after a missing directory
// leads nowhere, and returns the file's info. Relative filelist entries are
// joined to their filelist's directory, and so cleaned, before they get here.
func lookUp(path string) (resolved string, info fs.FileInfo, err error) {
	if resolved, err = filepath.EvalSymlinks(path); err != nil {
		return "", nil, err
	}
	return resolved, StatOrNil(resolved), nil
}

// maxLinks bounds the symlinks absentAt follows, which may form a loop.
const maxLinks = 40

// absentAt is where a file that lookUp does not find would appear, as a watch
// on its directory reports it: the path itself, with its directory resolved,
// and if a dangling symlink is there, where that leads.
func absentAt(path string) []string {
	var at []string
	for range maxLinks {
		dir, base := filepath.Split(path) // which, unlike Dir, leaves any ".." in place
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return append(at, path)
		}
		path = filepath.Join(dir, base)
		at = append(at, path)
		target, err := os.Readlink(path)
		if err != nil {
			return at
		}
		if !filepath.IsAbs(target) {
			target = dir + string(filepath.Separator) + target
		}
		path = target
	}
	return at
}

// sighting is a file as FilelistsChanged found it, with the directories it is
// named and found in: a file that is moved away and back keeps its own size and
// time, but not theirs.
type sighting struct{ file, namedIn, foundIn fs.FileInfo }

func (s sighting) same(o sighting) bool {
	return SameOnDisk(s.file, o.file) && SameOnDisk(s.namedIn, o.namedIn) && SameOnDisk(s.foundIn, o.foundIn)
}

// sight looks at the directories first, so a change made meanwhile shows in
// the next sighting if not in this one.
func sight(name string) sighting {
	dir, _ := filepath.Split(name)
	s := sighting{namedIn: StatOrNil(dir)}
	if resolved, err := filepath.EvalSymlinks(name); err == nil {
		s.foundIn = StatOrNil(filepath.Dir(resolved))
	}
	_, s.file, _ = lookUp(name)
	return s
}

// FilelistsChanged implements FilelistChecker.
//
// A file that differs from what was read, but is just as the previous call
// found it when it differed too, has not changed: it was so during the reading
// between the two calls, and another would go the same way. That should not
// happen, but if it did the workspace would be read again without end.
func (d *FilelistDiscoverer) FilelistsChanged() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	changed := false
	differ := make(map[string]sighting)
	for _, r := range d.read {
		if _, now, _ := lookUp(r.name); SameOnDisk(r.info, now) {
			continue
		}
		now := sight(r.name)
		if was, ok := d.differed[r.name]; !ok || !was.same(now) {
			changed = true
		}
		differ[r.name] = now
	}
	d.differed = differ
	return changed
}

// StatOrNil returns path's file info, or nil if there is none to be had, for
// SameOnDisk to compare.
func StatOrNil(path string) fs.FileInfo {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	return info
}

// SameOnDisk reports whether two results of StatOrNil for one path show the
// same size and modification time, or no file both times. The inode is left
// out because some network filesystems do not keep it stable, and a filelist
// that always looked changed would have the workspace read again without end.
// A rewrite that keeps the size, within one tick of the filesystem's clock,
// goes unnoticed.
func SameOnDisk(was, now fs.FileInfo) bool {
	if was == nil || now == nil {
		return was == nil && now == nil
	}
	return was.Size() == now.Size() && was.ModTime().Equal(now.ModTime())
}

func (d *FilelistDiscoverer) expand(ctx context.Context, path string, st *discoveryState) {
	if ctx.Err() != nil {
		return
	}
	resolved, info, err := lookUp(path)
	id := resolved
	if err != nil {
		id = path
	}
	if st.seenFilelists[id] {
		d.warnf("skipping already-visited filelist %s (cyclic or duplicate reference)", path)
		return
	}
	st.seenFilelists[id] = true

	var data []byte
	read := readFilelist{name: path, info: info, watch: []string{resolved}}
	if err != nil {
		read.watch = absentAt(path)
	} else if data, err = os.ReadFile(resolved); errors.Is(err, fs.ErrNotExist) {
		read.info = nil
	}
	read.unreadable = err != nil && !errors.Is(err, fs.ErrNotExist)
	st.read = append(st.read, read)
	if err != nil {
		d.mu.Lock()
		last, known := d.texts[path]
		d.mu.Unlock()
		if !known {
			d.warnf("could not read filelist %s: %s", path, err)
			return
		}
		if !last.kept {
			d.warnf("could not read filelist %s: %s; keeping the files it listed until it can be read again", path, err)
		}
		data = last.data
	}
	st.texts[path] = filelistText{data: data, kept: err != nil}

	dir := filepath.Dir(path)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64<<10), maxFilelistLine)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		// A trailing "// comment" on an otherwise real entry (e.g.
		// "rtl/top.sv  // main product top", a common VCS-style filelist
		// convention) -- left unstripped, it glues onto the path, fails
		// symlink resolution below, and silently drops the file from the
		// workspace view (a log warning is the only trace). Stripped
		// before $VAR expansion, so a comment mentioning one doesn't get
		// expanded pointlessly.
		line = stripTrailingComment(line)
		if line == "" {
			continue
		}
		// Real EDA filelists routinely reference $WORKSPACE-style variables.
		line = os.ExpandEnv(line)

		entry := line
		treatAsFilelist, library := false, false
		if arg, ok := flagArg(line, "-f"); ok {
			entry, treatAsFilelist = arg, true
		} else if arg, ok := flagArg(line, "-F"); ok {
			// VCS's -F resolves relative paths against the filelist's own
			// directory where -f uses the tool's working directory; a
			// language server has no meaningful working directory, so both
			// resolve filelist-relative here, like every other entry.
			entry, treatAsFilelist = arg, true
		} else if arg, ok := flagArg(line, "-v"); ok {
			entry, library = arg, true // a library file is still Verilog source: index it
		} else if arg, ok := plusArg(line, "+incdir+"); ok {
			d.recordIncludeDirs(arg, dir, st)
			continue
		} else if arg, ok := plusArg(line, "+define+"); ok {
			recordDefines(arg, st)
			continue
		} else if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			// Other VCS/EDA-style options (-y, -sverilog, -timescale=..., ...)
			// configure a simulator, not the source view -- expected
			// content, skipped without warning.
			continue
		}

		if !filepath.IsAbs(entry) {
			entry = filepath.Join(dir, entry)
		}

		if treatAsFilelist || filelistExtensions[strings.ToLower(filepath.Ext(entry))] {
			d.expand(ctx, entry, st)
			continue
		}

		entryResolved, err := filepath.EvalSymlinks(entry)
		if err != nil {
			d.warnf("could not resolve source file %s (referenced from %s): %s", entry, path, err)
			st.read = append(st.read, readFilelist{name: entry, watch: absentAt(entry)})
			continue
		}
		if st.seenSources[entryResolved] {
			continue
		}
		st.seenSources[entryResolved] = true
		st.files = append(st.files, SourceFile{LogicalPath: entry, ResolvedPath: entryResolved, Library: library})
	}
	if err := scanner.Err(); err != nil {
		d.warnf("error reading filelist %s: %s", path, err)
	}
}

// stripTrailingComment removes a trailing "// comment" from line, if
// present, returning the (still whitespace-trimmed) remainder. The "//"
// must be preceded by whitespace to count -- a bare "//" glued directly
// onto other content is left alone, since a filesystem path can
// technically contain "//" (e.g. a redundant path separator) and this
// function has no way to tell that apart from a comment marker without
// the whitespace signal. A full-line comment ("line" itself starting
// with "//") is handled separately, before this is ever called.
func stripTrailingComment(line string) string {
	for i := 1; i+1 < len(line); i++ {
		if line[i] == '/' && line[i+1] == '/' && (line[i-1] == ' ' || line[i-1] == '\t') {
			return strings.TrimSpace(line[:i])
		}
	}
	return line
}

// flagArg returns the argument of a "-x <arg>"-style line if line starts
// with exactly the given flag followed by whitespace and a non-empty
// argument.
func flagArg(line, flag string) (string, bool) {
	rest, ok := strings.CutPrefix(line, flag)
	if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return "", false
	}
	arg := strings.TrimSpace(rest)
	if arg == "" {
		return "", false
	}
	return arg, true
}

// plusArg returns the argument of a "+flag+arg"-style line (VCS/EDA
// convention: no space, the flag and argument share one token) if line
// starts with exactly the given flag, e.g. plusArg("+incdir+/x", "+incdir+")
// returns ("/x", true).
func plusArg(line, flag string) (string, bool) {
	rest, ok := strings.CutPrefix(line, flag)
	if !ok || rest == "" {
		return "", false
	}
	return rest, true
}

// recordIncludeDirs adds every '+'-separated directory in arg (VCS allows
// "+incdir+dir1+dir2+dir3" as well as one directory per line) to st,
// resolving a relative one against baseDir like every other filelist entry
// and deduplicating across the whole recursive walk.
func (d *FilelistDiscoverer) recordIncludeDirs(arg, baseDir string, st *discoveryState) {
	for dir := range strings.SplitSeq(arg, "+") {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(baseDir, dir)
		}
		if st.seenIncludeDirs[dir] {
			continue
		}
		st.seenIncludeDirs[dir] = true
		st.includeDirs = append(st.includeDirs, dir)
	}
}

// recordDefines adds every '+'-separated NAME or NAME=VALUE in arg (VCS
// allows "+define+FOO+BAR=1+BAZ" as well as one define per line) to st.
func recordDefines(arg string, st *discoveryState) {
	for def := range strings.SplitSeq(arg, "+") {
		if def == "" {
			continue
		}
		name, value, _ := strings.Cut(def, "=")
		if name == "" {
			continue
		}
		st.defines[name] = value
	}
}

func (d *FilelistDiscoverer) warnf(format string, args ...any) {
	if d.warn != nil {
		d.warn(fmt.Sprintf(format, args...))
	}
}

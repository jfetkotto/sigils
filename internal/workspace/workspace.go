package workspace

import "context"

// Root is a resolved workspace root as reported by the LSP client.
type Root struct {
	URI  string
	Path string
}

// SourceFile is a single source file reachable from a Discoverer's
// filelist resolution.
type SourceFile struct {
	// LogicalPath is the path as referenced in the workspace -- it may
	// cross a symlink into a read-only network-cached repo checkout.
	LogicalPath string
	// ResolvedPath is the symlink-resolved real path, used for actual
	// file reads.
	ResolvedPath string

	// Reference marks a file reached only through Config.ReferenceFilelists:
	// it is read so its declarations resolve names, but it is not part of the
	// configured design view. Defines and IncludeDirs are the ones of the
	// reference filelist that reached it (shared by that filelist's files),
	// so its own conditional code is scanned under its own build's macros.
	Reference   bool
	Defines     map[string]string
	IncludeDirs []string

	// Library marks a "-v" file: it is part of the design view, but is read
	// on its own, sharing no macros with the other files.
	Library bool
}

// Discoverer resolves the set of source files that make up a project view.
// The target workspace is a multi-repo, symlinked monorepo -- some repo
// folders are read-only network-cache symlinks, others are locally fetched
// read-write clones -- with a source view defined by a top-level filelist
// that recursively references other filelists. Implementations must be
// symlink-aware. FilelistDiscoverer is the real implementation;
// StaticDiscoverer is a stub (no filesystem walking) used when a workspace
// has no .sigils.yaml filelist configuration.
type Discoverer interface {
	Roots(ctx context.Context) ([]Root, error)
	Files(ctx context.Context, root Root) ([]SourceFile, error)
}

// FilelistProvider is an optional capability a Discoverer can implement:
// it exposes filelist-derived configuration beyond the plain file list --
// the filelist files themselves (VisitedFilelists, so a caller can watch
// them for changes and trigger a rescan when they're edited, e.g. a new
// source file gets added to a product's filelist), the `+incdir+` search
// path (IncludeDirs), and the `+define+` set (Defines) -- both captured
// during the same Files() call, for feeding an SV-aware scanner's
// `include resolution and initial macro state.
type FilelistProvider interface {
	VisitedFilelists() []string
	IncludeDirs() []string
	Defines() map[string]string
}

// FilelistChecker is an optional capability of a FilelistProvider:
// FilelistsChanged reports whether any filelist now differs on disk from what
// the last Files() call read. A caller that watches the filelists asks once
// the watch is in place, since a change made before that produces no event.
type FilelistChecker interface {
	FilelistsChanged() bool

	// FilelistsUnreadable reports whether the last Files() call found a filelist
	// that is there but could not be read, and FilelistReadable whether one of
	// those can be now. No difference on disk need show that, nor any event.
	FilelistsUnreadable() bool
	FilelistReadable() bool
}

// StaticDiscoverer remembers the roots reported at initialize time. It
// does no filesystem walking or filelist parsing.
type StaticDiscoverer struct {
	roots []Root
}

// NewStaticDiscoverer returns a StaticDiscoverer reporting roots.
func NewStaticDiscoverer(roots []Root) *StaticDiscoverer {
	return &StaticDiscoverer{roots: roots}
}

// Roots returns the roots given to NewStaticDiscoverer.
func (d *StaticDiscoverer) Roots(ctx context.Context) ([]Root, error) {
	return d.roots, nil
}

// Files returns no files: a StaticDiscoverer has no filelists to expand.
func (d *StaticDiscoverer) Files(ctx context.Context, root Root) ([]SourceFile, error) {
	return nil, nil
}

package lspserver

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jfetkotto/sigils/internal/sv"
)

// mkdirT creates dir (and any missing parents), since writeFileT --
// unlike workspace's own test helper of the same name -- doesn't.
func mkdirT(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestIncludeResolverIncluderRelative(t *testing.T) {
	dir := t.TempDir()
	writeFileT(t, filepath.Join(dir, "top.sv"), "// root\n")
	writeFileT(t, filepath.Join(dir, "defs.svh"), "`define WIDTH 8\n")

	r := newIncludeResolverFactory(nil, nil)()
	text, resolvedURI, err := r.Resolve("defs.svh", pathToURI(filepath.Join(dir, "top.sv")))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if text != "`define WIDTH 8\n" {
		t.Fatalf("unexpected text: %q", text)
	}
	if resolvedURI != pathToURI(filepath.Join(dir, "defs.svh")) {
		t.Fatalf("resolvedURI = %q, want defs.svh's own URI", resolvedURI)
	}
}

func TestIncludeResolverFallsBackToIncdir(t *testing.T) {
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	incDir := filepath.Join(root, "inc")
	mkdirT(t, srcDir)
	mkdirT(t, incDir)
	writeFileT(t, filepath.Join(srcDir, "top.sv"), "// root\n")
	writeFileT(t, filepath.Join(incDir, "defs.svh"), "`define WIDTH 8\n")

	r := newIncludeResolverFactory([]string{incDir}, nil)()
	_, resolvedURI, err := r.Resolve("defs.svh", pathToURI(filepath.Join(srcDir, "top.sv")))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolvedURI != pathToURI(filepath.Join(incDir, "defs.svh")) {
		t.Fatalf("resolvedURI = %q, want the incdir-resolved defs.svh", resolvedURI)
	}
}

func TestIncludeResolverIncluderRelativeWinsOverIncdir(t *testing.T) {
	// Both a local and an incdir copy of the same filename exist -- the
	// includer-relative one must win, matching real `include semantics.
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	incDir := filepath.Join(root, "inc")
	mkdirT(t, srcDir)
	mkdirT(t, incDir)
	writeFileT(t, filepath.Join(srcDir, "top.sv"), "// root\n")
	writeFileT(t, filepath.Join(srcDir, "defs.svh"), "`define WIDTH 8\n")
	writeFileT(t, filepath.Join(incDir, "defs.svh"), "`define WIDTH 16\n")

	r := newIncludeResolverFactory([]string{incDir}, nil)()
	text, _, err := r.Resolve("defs.svh", pathToURI(filepath.Join(srcDir, "top.sv")))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if text != "`define WIDTH 8\n" {
		t.Fatalf("expected the includer-relative copy to win, got %q", text)
	}
}

func TestIncludeResolverNotFoundReturnsError(t *testing.T) {
	dir := t.TempDir()
	writeFileT(t, filepath.Join(dir, "top.sv"), "// root\n")

	r := newIncludeResolverFactory(nil, nil)()
	if _, _, err := r.Resolve("missing.svh", pathToURI(filepath.Join(dir, "top.sv"))); err == nil {
		t.Fatalf("expected an error for an unresolvable include")
	}
}

func TestIncludeResolverTracksResolvedPaths(t *testing.T) {
	dir := t.TempDir()
	writeFileT(t, filepath.Join(dir, "top.sv"), "// root\n")
	writeFileT(t, filepath.Join(dir, "a.svh"), "// a\n")
	writeFileT(t, filepath.Join(dir, "b.svh"), "// b\n")

	r := newIncludeResolverFactory(nil, nil)()
	topURI := pathToURI(filepath.Join(dir, "top.sv"))
	if _, _, err := r.Resolve("a.svh", topURI); err != nil {
		t.Fatalf("Resolve(a.svh): %v", err)
	}
	if _, _, err := r.Resolve("b.svh", topURI); err != nil {
		t.Fatalf("Resolve(b.svh): %v", err)
	}

	resolved := r.Resolved()
	want := map[string]bool{
		pathToURI(filepath.Join(dir, "a.svh")): true,
		pathToURI(filepath.Join(dir, "b.svh")): true,
	}
	if len(resolved) != len(want) {
		t.Fatalf("Resolved() = %v, want %v", resolved, want)
	}
	for _, uri := range resolved {
		if !want[uri] {
			t.Fatalf("unexpected resolved URI %s", uri)
		}
	}
}

func TestIncludeResolverDeduplicatesResolvedPaths(t *testing.T) {
	dir := t.TempDir()
	writeFileT(t, filepath.Join(dir, "top.sv"), "// root\n")
	writeFileT(t, filepath.Join(dir, "a.svh"), "// a\n")

	r := newIncludeResolverFactory(nil, nil)()
	topURI := pathToURI(filepath.Join(dir, "top.sv"))
	r.Resolve("a.svh", topURI)
	r.Resolve("a.svh", topURI)

	if resolved := r.Resolved(); len(resolved) != 1 {
		t.Fatalf("Resolved() = %v, want exactly 1 entry", resolved)
	}
}

func TestIncludeResolverFreshInstancePerCall(t *testing.T) {
	dir := t.TempDir()
	writeFileT(t, filepath.Join(dir, "top.sv"), "// root\n")
	writeFileT(t, filepath.Join(dir, "a.svh"), "// a\n")

	factory := newIncludeResolverFactory(nil, nil)
	r1 := factory()
	r1.Resolve("a.svh", pathToURI(filepath.Join(dir, "top.sv")))
	r2 := factory()

	if resolved := r2.Resolved(); len(resolved) != 0 {
		t.Fatalf("expected a fresh resolver from the factory to start with no resolved paths, got %v", resolved)
	}
}

// countingCache is an includeCache that counts the files it opens and the
// stats it makes, with a clock the test sets.
func countingCache() (c *includeCache, reads, stats *int, clock *time.Time) {
	c = newIncludeCache()
	reads, stats, clock = new(int), new(int), new(time.Time)
	*clock = time.Unix(1000, 0)
	c.now = func() time.Time { return *clock }
	read, stat := c.readFile, c.stat
	c.readFile = func(p string) ([]byte, error) { *reads++; return read(p) }
	c.stat = func(p string) (fs.FileInfo, error) { *stats++; return stat(p) }
	return c, reads, stats, clock
}

func TestIncludeCacheSkipsTheSearchAndTheRead(t *testing.T) {
	root, inc := t.TempDir(), t.TempDir()
	writeFileT(t, filepath.Join(root, "top.sv"), "// root\n")
	writeFileT(t, filepath.Join(inc, "defs.svh"), "`define A 1\n")
	cache, reads, stats, _ := countingCache()
	from := pathToURI(filepath.Join(root, "top.sv"))
	factory := newIncludeResolverFactory([]string{inc}, cache)

	for i := range 3 {
		r := factory()
		for range 4 { // a header is resolved many times in one scan
			text, uri, err := r.Resolve("defs.svh", from)
			if err != nil || text != "`define A 1\n" || uri != pathToURI(filepath.Join(inc, "defs.svh")) {
				t.Fatalf("resolve %d: %q %q %v", i, text, uri, err)
			}
		}
		uri := pathToURI(filepath.Join(inc, "defs.svh"))
		if got := r.Resolved(); len(got) != 1 || got[0] != uri {
			t.Fatalf("resolve %d: resolved %v, want [%s]", i, got, uri)
		}
	}
	if *reads != 1 {
		t.Errorf("read the header %d times, want 1", *reads)
	}
	// The first scan stats the includer's directory (a miss) and then the
	// header; each later scan stats only the header, once however often it
	// is included.
	if *stats != 4 {
		t.Errorf("made %d stats, want 4", *stats)
	}
}

func TestIncludeCacheSeesAChangedHeader(t *testing.T) {
	root := t.TempDir()
	hdr := filepath.Join(root, "defs.svh")
	writeFileT(t, filepath.Join(root, "top.sv"), "// root\n")
	writeFileT(t, hdr, "`define A 1\n")
	cache, _, _, _ := countingCache()
	from := pathToURI(filepath.Join(root, "top.sv"))
	factory := newIncludeResolverFactory(nil, cache)
	if text, _, _ := factory().Resolve("defs.svh", from); text != "`define A 1\n" {
		t.Fatalf("first: %q", text)
	}
	// Same modification time, new size: still noticed.
	info, _ := os.Stat(hdr)
	writeFileT(t, hdr, "`define A 12345\n")
	if err := os.Chtimes(hdr, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if text, _, _ := factory().Resolve("defs.svh", from); text != "`define A 12345\n" {
		t.Fatalf("after change: %q", text)
	}
	// Same size, new modification time: also noticed.
	writeFileT(t, hdr, "`define A 54321\n")
	later := info.ModTime().Add(time.Hour)
	if err := os.Chtimes(hdr, later, later); err != nil {
		t.Fatal(err)
	}
	if text, _, _ := factory().Resolve("defs.svh", from); text != "`define A 54321\n" {
		t.Fatalf("after touch: %q", text)
	}
}

func TestIncludeCacheSearchesAgainWhenInvalidatedOrOld(t *testing.T) {
	root, inc := t.TempDir(), t.TempDir()
	writeFileT(t, filepath.Join(root, "top.sv"), "// root\n")
	writeFileT(t, filepath.Join(inc, "defs.svh"), "far\n")
	cache, _, _, clock := countingCache()
	from := pathToURI(filepath.Join(root, "top.sv"))
	factory := newIncludeResolverFactory([]string{inc}, cache)
	if text, _, _ := factory().Resolve("defs.svh", from); text != "far\n" {
		t.Fatalf("first: %q", text)
	}

	// A header that now shadows it, earlier in the search order.
	writeFileT(t, filepath.Join(root, "defs.svh"), "near\n")
	if text, _, _ := factory().Resolve("defs.svh", from); text != "far\n" {
		t.Fatalf("before invalidating the remembered place is trusted: %q", text)
	}
	cache.Invalidate()
	if text, _, _ := factory().Resolve("defs.svh", from); text != "near\n" {
		t.Fatalf("after invalidating: %q", text)
	}

	// The same through age.
	writeFileT(t, filepath.Join(root, "defs.svh"), "nearer\n")
	if err := os.Rename(filepath.Join(root, "defs.svh"), filepath.Join(root, "other.svh")); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(resolutionTTL + time.Second)
	if text, _, _ := factory().Resolve("defs.svh", from); text != "far\n" {
		t.Fatalf("after the remembered place is old: %q", text)
	}
}

func TestIncludeCacheFallsBackWhenTheFileIsGone(t *testing.T) {
	root := t.TempDir()
	writeFileT(t, filepath.Join(root, "top.sv"), "// root\n")
	writeFileT(t, filepath.Join(root, "defs.svh"), "x\n")
	cache, _, _, _ := countingCache()
	from := pathToURI(filepath.Join(root, "top.sv"))
	factory := newIncludeResolverFactory(nil, cache)
	if _, _, err := factory().Resolve("defs.svh", from); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "defs.svh")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := factory().Resolve("defs.svh", from); err == nil {
		t.Fatal("resolved an include that no longer exists")
	}
}

func TestServerSharesOneIncludeCache(t *testing.T) {
	if newTestServer().includes == nil {
		t.Fatal("a new server has no include cache")
	}
}

// newIncludeResolverFactory is a factory whose resolvers read headers from
// disk only.
func newIncludeResolverFactory(incdirs []string, cache *includeCache) sv.ResolverFactory {
	return newBufferedIncludeResolverFactory(incdirs, cache, nil)
}

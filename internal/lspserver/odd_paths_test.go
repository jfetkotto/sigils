package lspserver

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfetkotto/sigils/internal/workspace"
)

func symlinkT(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("no symlinks here: %s", err)
	}
}

// oddWorkspace writes a workspace whose top.f is filelist, with $WS standing
// for its directory, and returns that directory and a server and discoverer for
// it, opened as root says.
//
// x.sv, x.f (naming from_x.sv) and inc/x.svh are there. link leads to a
// directory elsewhere, dangling.sv to a file that is not there in a directory
// that is, and loop.sv to itself.
func oddWorkspace(t *testing.T, filelist string, root func(dir string) string) (*Server, string, *workspace.FilelistDiscoverer) {
	t.Helper()
	base := evalSymT(t, t.TempDir())
	dir := filepath.Join(base, "ws")
	for _, d := range []string{"ws/inc", "ws/links", "elsewhere/deep", "target"} {
		mkdirT(t, filepath.Join(base, d))
	}
	symlinkT(t, filepath.Join(base, "elsewhere", "deep"), filepath.Join(dir, "link"))
	symlinkT(t, filepath.Join("..", "..", "target", "late.sv"), filepath.Join(dir, "links", "dangling.sv"))
	symlinkT(t, "loop.sv", filepath.Join(dir, "links", "loop.sv"))
	symlinkT(t, dir, filepath.Join(base, "wslink"))
	t.Setenv("WS", dir)
	writeFileT(t, filepath.Join(dir, "top.f"), "top.sv\n"+filelist+"\n")
	writeFileT(t, filepath.Join(dir, "top.sv"), "`include \"x.svh\"\n`include \"absent.svh\"\n`include \""+dir+"/build/../inc/x.svh\"\nmodule top;\nendmodule\n")
	writeFileT(t, filepath.Join(dir, "x.sv"), "module x;\nendmodule\n")
	writeFileT(t, filepath.Join(dir, "x.f"), "from_x.sv\n")
	writeFileT(t, filepath.Join(dir, "from_x.sv"), "module from_x;\nendmodule\n")
	writeFileT(t, filepath.Join(dir, "inc", "x.svh"), "module in_header;\nendmodule\n")

	path := dir
	if root != nil {
		path = root(dir)
	}
	s := newTestServer()
	s.watchDebounce, s.macroDebounce = time.Millisecond, time.Millisecond
	return s, dir, workspace.NewFilelistDiscoverer(workspace.Root{Path: path}, workspace.Config{Filelists: []string{"top.f"}}, func(msg string) { t.Log(msg) })
}

// countingDiscoverer counts the readings of the workspace.
type countingDiscoverer struct {
	*workspace.FilelistDiscoverer
	readings atomic.Int32
}

func (d *countingDiscoverer) Files(ctx context.Context, root workspace.Root) ([]workspace.SourceFile, error) {
	d.readings.Add(1)
	return d.FilelistDiscoverer.Files(ctx, root)
}

// A workspace that nobody touches is read once, however its files are named. A
// path resolved in one way when it is read and in another when it is compared
// would look changed each time, and have the workspace read without end.
func TestUntouchedWorkspaceIsReadOnce(t *testing.T) {
	wslink := func(dir string) string { return filepath.Join(filepath.Dir(dir), "wslink") }
	for _, c := range []struct {
		name, filelist string
		root           func(dir string) string
	}{
		{name: "source past a missing directory", filelist: "$WS/build/../x.sv"},
		{name: "source past a link", filelist: "$WS/link/../x.sv"},
		{name: "source past a link and a missing directory", filelist: "$WS/link/no/../../x.sv"},
		{name: "relative source past a missing directory", filelist: "build/../x.sv"},
		{name: "relative source past a link", filelist: "link/../x.sv"},
		{name: "library past a missing directory", filelist: "-v $WS/build/../x.sv"},
		{name: "filelist past a missing directory", filelist: "-f $WS/build/../x.f"},
		{name: "filelist past a link", filelist: "-F $WS/link/../x.f"},
		{name: "bare filelist past a missing directory", filelist: "$WS/build/../x.f"},
		{name: "include directory past a missing directory", filelist: "+incdir+$WS/build/../inc"},
		{name: "include directory past a link", filelist: "+incdir+$WS/link/../inc"},
		{name: "trailing slash", filelist: "$WS/x.sv/\n$WS/no.sv/\n-f $WS/x.f/\n+incdir+$WS/inc/"},
		{name: "doubled slashes and dots", filelist: "$WS//./x.sv\n$WS//./no.sv\n-f $WS//./x.f"},
		{name: "other case", filelist: "$WS/X.SV\n$WS/NO.sv\n-f $WS/X.F\n+incdir+$WS/INC"},
		{name: "dangling link", filelist: "links/dangling.sv\n$WS/links/dangling.sv\n-f links/dangling.sv"},
		{name: "link to itself", filelist: "links/loop.sv\n-f links/loop.sv"},
		{name: "a directory", filelist: "$WS/inc\n-f $WS/inc\n$WS/link/..\n."},
		{name: "past a file", filelist: "$WS/x.sv/../x.sv\n$WS/x.sv/y.sv\n-f $WS/x.f/../x.f"},
		{name: "root is a link", filelist: "x.sv\nno.sv\n-f x.f\n-f no.f\n$WS/build/../x.sv\n+incdir+inc", root: wslink},
		{name: "root with a trailing slash", filelist: "x.sv\nno.sv\n-f no.f", root: func(dir string) string { return dir + "/" }},
		{name: "root past a missing directory", filelist: "x.sv\nno.sv", root: func(dir string) string { return dir + "/build/.." }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir, d := oddWorkspace(t, c.filelist, c.root)
			armed := make(chan struct{}, 1000)
			s.watchArmed = func() { armed <- struct{}{} }
			counted := &countingDiscoverer{FilelistDiscoverer: d}
			startReading(t, s, counted)
			waitArmed(t, armed)
			// A reading that is due comes before the event for this change is
			// handled, and then finds the change itself.
			writeFileT(t, filepath.Join(dir, "top.sv"), "module changed;\nendmodule\n")
			waitForModule(t, s, "changed", true)
			if n := counted.readings.Load(); n != 1 {
				t.Fatalf("the workspace was read %d times though no filelist changed", n)
			}
		})
	}
}

// An absolute entry is looked up as the operating system does, and a relative
// one is joined to its filelist's directory first, which takes out any "..".
func TestOddPathsResolve(t *testing.T) {
	for _, c := range []struct {
		filelist, module string
		want             bool
	}{
		{"$WS/build/../x.sv", "x", false},
		{"$WS/link/../x.sv", "x", false},
		{"$WS/inc/../x.sv", "x", true},
		{"build/../x.sv", "x", true},
		{"link/../x.sv", "x", true},
		{"-f $WS/build/../x.f", "from_x", false},
		{"-f $WS/link/../x.f", "from_x", false},
		{"-f $WS/inc/../x.f", "from_x", true},
		{"-f build/../x.f", "from_x", true},
		// The one that is missing does not stand in for the one that is there.
		{"-f $WS/build/../x.f\n-f x.f", "from_x", true},
	} {
		t.Run(c.filelist, func(t *testing.T) {
			s, _, d := oddWorkspace(t, c.filelist, nil)
			s.rebuildIndex(t.Context(), d, nil)
			if _, ok := s.index.Lookup(c.module); ok != c.want {
				t.Errorf("module %s: indexed = %v, want %v", c.module, ok, c.want)
			}
		})
	}
}

// An entry that is a dangling link is read once the link leads somewhere,
// because its target appears or because it is made to point elsewhere.
func TestDanglingLinkComesToLeadSomewhere(t *testing.T) {
	for _, how := range []string{"target appears", "link replaced"} {
		for _, entry := range []string{"links/dangling.sv", "-f links/dangling.sv"} {
			t.Run(how+", "+entry, func(t *testing.T) {
				if how == "link replaced" && runtime.GOOS != "linux" {
					t.Skip("on macOS and the BSDs, fsnotify v1.10.1 stops looking for new files in a directory at the first dangling link")
				}
				s, dir, d := oddWorkspace(t, entry, nil)
				armed := make(chan struct{}, 1000)
				s.watchArmed = func() { armed <- struct{}{} }
				startReading(t, s, d)
				waitArmed(t, armed)
				text, module := "module late;\nendmodule\n", "late"
				if entry != "links/dangling.sv" {
					text, module = filepath.Join(dir, "x.sv")+"\n", "x"
				}
				if how == "target appears" {
					writeFileT(t, filepath.Join(filepath.Dir(dir), "target", "late.sv"), text)
				} else {
					other := filepath.Join(filepath.Dir(dir), "elsewhere", "other.sv")
					writeFileT(t, other, text)
					symlinkT(t, other, filepath.Join(dir, "links", "new"))
					renameT(t, filepath.Join(dir, "links", "new"), filepath.Join(dir, "links", "dangling.sv"))
				}
				waitForModule(t, s, module, true)
			})
		}
	}
}

// Files that come and go beside a listed link that leads nowhere are nothing
// to read the workspace again for.
func TestFilesBesideADanglingLink(t *testing.T) {
	s, dir, d := oddWorkspace(t, "+incdir+links\nlinks/dangling.sv", nil)
	armed := make(chan struct{}, 1000)
	s.watchArmed = func() { armed <- struct{}{} }
	counted := &countingDiscoverer{FilelistDiscoverer: d}
	startReading(t, s, counted)
	waitArmed(t, armed)
	writeFileT(t, filepath.Join(dir, "links", "z.log"), "x")
	writeFileT(t, filepath.Join(dir, "links", "a.log"), "x")
	// top.sv includes this one, so its event is seen to be handled, after those
	// of the others in the directory.
	writeFileT(t, filepath.Join(dir, "links", "absent.svh"), "module present;\nendmodule\n")
	waitForModule(t, s, "present", true)
	if n := counted.readings.Load(); n != 1 {
		t.Fatalf("the workspace was read %d times though no filelist changed", n)
	}
}

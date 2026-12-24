package lspserver

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfetkotto/svparse/v2/ast"
	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// unwatchedDiscoverer is a filelist workspace that calls beforeWatch once,
// after the first reading of the workspace has ended and before its files are
// watched: indexAndWatch asks for the filelists to watch between the two.
// afterFiles, if set, is called with the number of the reading once discovery
// has found its files.
type unwatchedDiscoverer struct {
	*workspace.FilelistDiscoverer
	beforeWatch func()
	once        sync.Once
	afterFiles  func(reading int)
	readings    int
}

func (d *unwatchedDiscoverer) Files(ctx context.Context, root workspace.Root) ([]workspace.SourceFile, error) {
	files, err := d.FilelistDiscoverer.Files(ctx, root)
	d.readings++
	if d.afterFiles != nil {
		d.afterFiles(d.readings)
	}
	return files, err
}

func (d *unwatchedDiscoverer) VisitedFilelists() []string {
	d.once.Do(d.beforeWatch)
	return d.FilelistDiscoverer.VisitedFilelists()
}

// unwatchedWorkspace writes a workspace whose top.sv includes defs.svh and
// returns a server for it, its directory and its discoverer.
func unwatchedWorkspace(t *testing.T) (*Server, string, *unwatchedDiscoverer) {
	t.Helper()
	dir := evalSymT(t, t.TempDir())
	writeFileT(t, filepath.Join(dir, "top.f"), "top.sv\nleaf.sv\n")
	writeFileT(t, filepath.Join(dir, "top.sv"), "`include \"defs.svh\"\nmodule top;\nendmodule\n`ifdef OLD\nmodule from_old;\nendmodule\n`else\nmodule from_new;\nendmodule\n`endif\n")
	writeFileT(t, filepath.Join(dir, "defs.svh"), "`define OLD\n")
	writeFileT(t, filepath.Join(dir, "leaf.sv"), "module leaf;\nendmodule\n")
	writeFileT(t, filepath.Join(dir, "extra.sv"), "module extra;\nendmodule\n")
	s := newTestServer()
	s.watchDebounce = time.Millisecond
	s.macroDebounce = time.Millisecond
	d := &unwatchedDiscoverer{
		FilelistDiscoverer: workspace.NewFilelistDiscoverer(workspace.Root{Path: dir}, workspace.Config{Filelists: []string{"top.f"}}, func(msg string) { t.Log(msg) }),
		beforeWatch:        func() {},
	}
	return s, dir, d
}

// afterScanOf calls f once, after the next scan of path by s and before the
// scan is written to the index.
func afterScanOf(t *testing.T, s *Server, path string, f func()) {
	t.Helper()
	want := pathToURI(path)
	var once sync.Once
	hook := func(uri string) {
		if uri == want {
			once.Do(f)
		}
	}
	s.index.SetAfterScanHook(hook)
	t.Cleanup(func() { s.index.SetAfterScanHook(nil) })
}

// oneWorker has a reading scan its files one at a time, in filelist order.
func oneWorker(t *testing.T) {
	t.Helper()
	old := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(old) })
}

func removeT(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
}

func renameT(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Error(err)
	}
}

func startReading(t *testing.T, s *Server, d workspace.Discoverer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := s.indexAndWatch(ctx, d)
	t.Cleanup(func() { cancel(); <-ended }) // before the files are removed; see badDescriptor
}

// waitArmed waits for watchFiles to have registered its directories once more.
func waitArmed(t *testing.T, armed <-chan struct{}) {
	t.Helper()
	select {
	case <-armed:
	case <-time.After(5 * time.Second):
		t.Fatal("the workspace was not watched again")
	}
}

func waitForModule(t *testing.T, s *Server, name string, want bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := s.index.Lookup(name); ok == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("module %s: indexed = %v, want %v", name, !want, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A file that changes after it was read and before it is watched produces no
// event, and nothing would read it again until its next change: the index has
// to catch up with it when the watching starts.
func TestChangeBeforeWatchingIsReindexed(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, dir string)
		module string
		want   bool
	}{
		{"source file", func(t *testing.T, dir string) {
			writeFileT(t, filepath.Join(dir, "leaf.sv"), "module renamed;\nendmodule\n")
		}, "renamed", true},
		{"removed source file", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "leaf.sv")); err != nil {
				t.Fatal(err)
			}
		}, "leaf", false},
		{"included header", func(t *testing.T, dir string) {
			writeFileT(t, filepath.Join(dir, "defs.svh"), "\n")
		}, "from_new", true},
		{"filelist", func(t *testing.T, dir string) {
			writeFileT(t, filepath.Join(dir, "top.f"), "top.sv\nleaf.sv\nextra.sv\n")
		}, "extra", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, dir, d := unwatchedWorkspace(t)
			changed := make(chan struct{})
			d.beforeWatch = func() { c.change(t, dir); close(changed) }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s.indexAndWatch(ctx, d)
			<-changed // the reading has ended, so what it indexed is there to be corrected
			waitForModule(t, s, c.module, c.want)
		})
	}
}

// A header is read by each file that includes it and then for itself. When it
// changes in between, its own entry is up to date but its includers' are not,
// so it is the first of those reads that counts.
func TestHeaderChangedDuringReadingRescansItsIncluder(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	afterScanOf(t, s, filepath.Join(dir, "top.sv"), func() { writeFileT(t, filepath.Join(dir, "defs.svh"), "\n") })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.indexAndWatch(ctx, d)
	waitForModule(t, s, "from_new", true)
}

// A workspace that did not change while it was read is not read or scanned
// again: that would cost a large one a second reading at every start, and
// discard the semantic pass over the first.
func TestUnchangedWorkspaceHasNothingMissed(t *testing.T) {
	s, _, d := unwatchedWorkspace(t)
	ctx := context.Background()
	found := s.discover(ctx, d)
	files, _ := s.applyRebuild(ctx, d, found, nil)
	if len(files) != 3 { // top.sv, leaf.sv and the header top.sv includes
		t.Fatalf("read %v, want 3 files", files)
	}
	if changed, filelist := s.changedSinceRead(ctx, d, found, files); len(changed) > 0 || filelist {
		t.Errorf("reported %v changed, filelist changed = %t", changed, filelist)
	}
}

// A header deleted after its includer read it cannot be read for itself. It is
// still compared and watched, so the includer does not keep its macros, and
// the header is indexed if it comes back.
func TestHeaderDeletedDuringReading(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	defs := filepath.Join(dir, "defs.svh")
	afterScanOf(t, s, filepath.Join(dir, "top.sv"), func() { removeT(t, defs) })
	startReading(t, s, d)
	waitForModule(t, s, "from_new", true)

	writeFileT(t, defs, "module returned;\nendmodule\n")
	waitForModule(t, s, "returned", true)
}

// The same header written again before it is watched is noticed, and so are the
// edits made to it once it is.
func TestHeaderDeletedAndRewrittenDuringReading(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	defs := filepath.Join(dir, "defs.svh")
	afterScanOf(t, s, filepath.Join(dir, "top.sv"), func() { removeT(t, defs) })
	d.beforeWatch = func() { writeFileT(t, defs, "// nothing\n") }
	startReading(t, s, d)
	waitForModule(t, s, "from_new", true)

	writeFileT(t, defs, "`define OLD 1\n")
	waitForModule(t, s, "from_old", true)
}

// unwatchedMacros is unwatchedWorkspace with a filelist whose files share
// macros: user.sv declares with_old while mac.sv defines OLD.
func unwatchedMacros(t *testing.T) (*Server, string, *unwatchedDiscoverer) {
	t.Helper()
	s, dir, d := unwatchedWorkspace(t)
	writeFileT(t, filepath.Join(dir, "top.f"), "first.sv\nmac.sv\nuser.sv\n")
	writeFileT(t, filepath.Join(dir, "first.sv"), "module first;\nendmodule\n")
	writeFileT(t, filepath.Join(dir, "mac.sv"), "`define OLD\nmodule mac;\nendmodule\n")
	writeFileT(t, filepath.Join(dir, "user.sv"), "`ifdef OLD\nmodule with_old;\nendmodule\n`else\nmodule without_old;\nendmodule\n`endif\n")
	return s, dir, d
}

// The macros of the design's files are read before any of them is scanned, so
// a file deleted between the two has to be stamped before the first.
func TestListedFileDeletedDuringFirstReading(t *testing.T) {
	oneWorker(t)
	s, dir, d := unwatchedMacros(t)
	afterScanOf(t, s, filepath.Join(dir, "first.sv"), func() { removeT(t, filepath.Join(dir, "mac.sv")) })
	startReading(t, s, d)
	waitForModule(t, s, "without_old", true)
}

// In a later reading the index still holds a deleted file from the one before,
// whether it goes once the files are being scanned or as soon as discovery has
// found it.
func TestListedFileDeletedDuringLaterReading(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(map[bool]string{false: "while scanning", true: "after discovery"}[early], func(t *testing.T) {
			oneWorker(t)
			s, dir, d := unwatchedMacros(t)
			mac := filepath.Join(dir, "mac.sv")
			d.afterFiles = func(reading int) {
				if reading != 2 {
					return
				}
				if early {
					removeT(t, mac)
				} else {
					afterScanOf(t, s, filepath.Join(dir, "first.sv"), func() { removeT(t, mac) })
				}
			}
			armed := make(chan struct{}, 8)
			s.watchArmed = func() { armed <- struct{}{} }
			startReading(t, s, d)
			waitArmed(t, armed)
			waitForModule(t, s, "mac", true)
			writeFileT(t, filepath.Join(dir, "top.f"), "first.sv\nmac.sv\nuser.sv\nextra.sv\n")
			waitArmed(t, armed)
			waitForModule(t, s, "mac", false)
			waitForModule(t, s, "without_old", true)
		})
	}
}

// A file or header that is missing for good is dealt with once: it must not
// have the workspace read, or its dependents scanned, over and over.
func TestMissingFilesAreHandledOnce(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	writeFileT(t, filepath.Join(dir, "top.f"), "top.sv\nnever.sv\nleaf.sv\nextra.sv\n")
	writeFileT(t, filepath.Join(dir, "extra.sv"), "`include \"never.svh\"\nmodule extra;\nendmodule\n")
	topURI := pathToURI(filepath.Join(dir, "top.sv"))
	var topScans, armings atomic.Int32
	hook := func(uri string) {
		if uri == topURI && topScans.Add(1) == 1 {
			removeT(t, filepath.Join(dir, "defs.svh"))
			removeT(t, filepath.Join(dir, "leaf.sv"))
		}
	}
	s.index.SetAfterScanHook(hook)
	t.Cleanup(func() { s.index.SetAfterScanHook(nil) })
	s.watchArmed = func() { armings.Add(1) }
	startReading(t, s, d)
	waitForModule(t, s, "from_new", true)
	waitForModule(t, s, "leaf", false)

	// Each edit is handled by the same loop that would be repeating itself.
	for _, name := range []string{"one", "two", "three"} {
		writeFileT(t, filepath.Join(dir, "extra.sv"), "`include \"never.svh\"\nmodule "+name+";\nendmodule\n")
		waitForModule(t, s, name, true)
	}
	if n := topScans.Load(); n != 2 { // the reading, then the catching up
		t.Errorf("top.sv was scanned %d times, want 2", n)
	}
	if n := armings.Load(); n != 1 {
		t.Errorf("the workspace was watched afresh %d times, want 1", n)
	}

	// The next reading finds them missing from the start.
	ctx := context.Background()
	found := s.discover(ctx, d.FilelistDiscoverer)
	files, _ := s.applyRebuild(ctx, d.FilelistDiscoverer, found, nil)
	if changed, filelist := s.changedSinceRead(ctx, d.FilelistDiscoverer, found, files); len(changed) > 0 || filelist {
		t.Errorf("the next reading reported %v changed, filelist changed = %t", changed, filelist)
	}
}

// A filelist that is missing takes none of its files out of the index, and is
// read again when it returns, whether it went before it was watched or after.
func TestFilelistGoneThenBack(t *testing.T) {
	for _, watched := range []bool{false, true} {
		t.Run(map[bool]string{false: "gone before the watch", true: "gone after the watch"}[watched], func(t *testing.T) {
			s, dir, d := unwatchedWorkspace(t)
			top, nested := filepath.Join(dir, "top.f"), filepath.Join(dir, "nested.f")
			writeFileT(t, top, "top.sv\nnested.f\n")
			writeFileT(t, nested, "leaf.sv\n")
			gone := func() { removeT(t, top); removeT(t, nested) }
			armed := make(chan struct{}, 8)
			s.watchArmed = func() { armed <- struct{}{} }
			if !watched {
				d.beforeWatch = gone
			}
			startReading(t, s, d)
			waitArmed(t, armed)
			if watched {
				gone()
			}
			waitArmed(t, armed) // read again without them
			for _, name := range []string{"top", "leaf"} {
				if _, ok := s.index.Lookup(name); !ok {
					t.Errorf("module %s left the index while its filelist was missing", name)
				}
			}
			writeFileT(t, nested, "leaf.sv\nextra.sv\n")
			writeFileT(t, top, "nested.f\n")
			waitForModule(t, s, "extra", true)
			waitForModule(t, s, "top", false)
			waitForModule(t, s, "leaf", true)
		})
	}
}

// A nested filelist that is missing keeps its files only while another still
// names it.
func TestFilelistNoLongerNamedDropsItsFiles(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	top, nested := filepath.Join(dir, "top.f"), filepath.Join(dir, "nested.f")
	writeFileT(t, top, "top.sv\nnested.f\n")
	writeFileT(t, nested, "leaf.sv\n")
	armed := make(chan struct{}, 8)
	s.watchArmed = func() { armed <- struct{}{} }
	startReading(t, s, d)
	waitArmed(t, armed)
	removeT(t, nested)
	waitArmed(t, armed)
	waitForModule(t, s, "leaf", true)
	writeFileT(t, top, "top.sv\n")
	waitForModule(t, s, "leaf", false)
}

// A filelist, or a source file one names, that is missing from the start is
// read when it is first written.
func TestListedFileAppears(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	top, late := filepath.Join(dir, "top.f"), filepath.Join(dir, "late.sv")
	removeT(t, top)
	armed := make(chan struct{}, 8)
	s.watchArmed = func() { armed <- struct{}{} }
	startReading(t, s, d)
	waitArmed(t, armed)
	writeFileT(t, top, "late.sv\n")
	waitArmed(t, armed)
	writeFileT(t, late, "module late;\nendmodule\n")
	waitForModule(t, s, "late", true)
}

// The macros of the design's files are read first, headers included, so a
// header can be read for those and be gone when its includer is scanned. The
// include then resolves to nothing, and must again once the header is back.
func TestHeaderGoneWhenItsIncluderIsScanned(t *testing.T) {
	for _, late := range []bool{false, true} {
		for _, moved := range []bool{false, true} {
			t.Run(map[bool]string{false: "back before the watch", true: "back after the watch"}[late]+map[bool]string{false: ", rewritten", true: ", moved"}[moved], func(t *testing.T) {
				oneWorker(t)
				s, dir, d := unwatchedWorkspace(t)
				writeFileT(t, filepath.Join(dir, "top.f"), "leaf.sv\ntop.sv\n")
				const text = "`define OLD\nmodule in_header;\nendmodule\n"
				defs := filepath.Join(dir, "defs.svh")
				writeFileT(t, defs, text)
				back := func() { writeFileT(t, defs, text+"// back\n") }
				if moved {
					back = func() { renameT(t, defs+".away", defs) }
				}
				afterScanOf(t, s, filepath.Join(dir, "leaf.sv"), func() { renameT(t, defs, defs+".away") })
				armed := make(chan struct{}, 8)
				s.watchArmed = func() { armed <- struct{}{} }
				if !late {
					d.beforeWatch = back
				}
				startReading(t, s, d)
				waitArmed(t, armed)
				if late {
					waitForModule(t, s, "from_new", true)
					back()
				}
				waitForModule(t, s, "from_old", true)
				waitForModule(t, s, "in_header", true)

				// It is watched from then on, though the reading never found it.
				writeFileT(t, defs, "// nothing\n")
				waitForModule(t, s, "from_new", true)
			})
		}
	}
}

// A file moved away for its scan and back has the stamp it had, and is not in
// the index.
func TestListedFileMovedAwayAndBack(t *testing.T) {
	oneWorker(t)
	s, dir, d := unwatchedWorkspace(t)
	leaf := filepath.Join(dir, "leaf.sv")
	afterScanOf(t, s, filepath.Join(dir, "top.sv"), func() { renameT(t, leaf, leaf+".away") })
	d.beforeWatch = func() { renameT(t, leaf+".away", leaf) }
	startReading(t, s, d)
	waitForModule(t, s, "leaf", true)
}

// With no reading under way: a header's includers are scanned again when it
// returns after its deletion was handled, and when it is first written, also
// in an include directory that had nothing else to watch.
func TestHeaderAppears(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	inc := filepath.Join(dir, "inc")
	if err := os.Mkdir(inc, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, filepath.Join(dir, "top.f"), "+incdir+inc\ntop.sv\nleaf.sv\n")
	writeFileT(t, filepath.Join(dir, "leaf.sv"), "`include \"first.svh\"\nmodule leaf;\nendmodule\n`ifdef FIRST\nmodule with_first;\nendmodule\n`endif\n")
	armed := make(chan struct{}, 8)
	s.watchArmed = func() { armed <- struct{}{} }
	startReading(t, s, d)
	waitArmed(t, armed)
	waitForModule(t, s, "from_old", true)

	defs := filepath.Join(dir, "defs.svh")
	removeT(t, defs)
	waitForModule(t, s, "from_new", true)
	writeFileT(t, defs, "`define OLD\n// back\n")
	waitForModule(t, s, "from_old", true)

	writeFileT(t, filepath.Join(inc, "first.svh"), "`define FIRST\n")
	waitForModule(t, s, "with_first", true)
}

// A header is watched from its creation also when its includer has been
// scanned before the event for it is handled, here by the editor.
func TestNewHeaderScannedByAnEditFirst(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	leaf, header := filepath.Join(dir, "leaf.sv"), filepath.Join(dir, "new.svh")
	const text = "`include \"new.svh\"\nmodule leaf;\nendmodule\n"
	armed, proceed := make(chan struct{}, 8), make(chan struct{})
	s.watchArmed = func() { armed <- struct{}{}; <-proceed }
	startReading(t, s, d)
	waitArmed(t, armed) // and no event is handled until proceed
	writeFileT(t, header, "module in_header;\nendmodule\n")
	openText(t, s, pathToURI(leaf), text)
	waitForModule(t, s, "in_header", true)
	close(proceed)

	writeFileT(t, header, "module changed_header;\nendmodule\n")
	waitForModule(t, s, "changed_header", true)
}

// unreadableT takes away the permission to read path, and returns what gives
// it back.
func unreadableT(t *testing.T, path string) (restore func()) {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("this user can read any file")
	}
	return func() {
		if err := os.Chmod(path, 0o644); err != nil {
			t.Error(err)
		}
	}
}

// A filelist that is there but cannot be read is read as soon as it can be,
// though neither its size nor its time shows that anything has changed.
func TestFilelistUnreadableForAWhile(t *testing.T) {
	for _, when := range []string{"during one reading", "until after the watch"} {
		t.Run(when, func(t *testing.T) {
			s, dir, d := unwatchedWorkspace(t)
			top := filepath.Join(dir, "top.f")
			var restore func()
			d.beforeWatch = func() {
				writeFileT(t, top, "top.sv\nextra.sv\n# leaf.sv is not named any more\n")
				restore = unreadableT(t, top)
			}
			armed := make(chan struct{}, 1000)
			s.watchArmed = func() { armed <- struct{}{} }
			var readings atomic.Int32
			d.afterFiles = func(reading int) {
				readings.Store(int32(reading))
				if reading == 2 && when == "during one reading" {
					restore()
				}
			}
			startReading(t, s, d)
			waitArmed(t, armed)
			waitArmed(t, armed)
			if when == "until after the watch" {
				waitForModule(t, s, "leaf", true) // kept meanwhile
				restore()
			}
			waitForModule(t, s, "extra", true)
			waitForModule(t, s, "leaf", false)
			if n := readings.Load(); n != 3 {
				t.Errorf("the workspace was read %d times, want 3: at first, for the change, and once the filelist could be read", n)
			}
		})
	}
}

// A header that the macro timer's scan is the first to reach, or to miss, is
// watched and scanned like one reached any other way, and so is one that an
// edit not yet saved is the first to name.
func TestHeaderFirstReachedByTheMacroTimer(t *testing.T) {
	for _, c := range []struct {
		name          string
		missing, edit bool
	}{
		{name: "there"}, {name: "missing", missing: true},
		{name: "there, by an edit", edit: true}, {name: "missing, by an edit", missing: true, edit: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, dir, d := unwatchedWorkspace(t)
			header := filepath.Join(dir, "inc", "h.svh")
			mkdirT(t, filepath.Dir(header))
			writeFileT(t, filepath.Join(dir, "top.f"), "+incdir+inc\na.sv\nb.sv\n")
			writeFileT(t, filepath.Join(dir, "a.sv"), "module a;\nendmodule\n")
			writeFileT(t, filepath.Join(dir, "b.sv"), "`ifdef USE\n`include \"h.svh\"\nmodule used;\nendmodule\n`endif\n")
			if !c.missing {
				writeFileT(t, header, "module h1;\nendmodule\n")
			}
			armed := make(chan struct{}, 8)
			s.watchArmed = func() { armed <- struct{}{} }
			startReading(t, s, d)
			waitArmed(t, armed)
			if c.edit {
				openText(t, s, pathToURI(filepath.Join(dir, "b.sv")), "`include \"h.svh\"\nmodule used;\nendmodule\n")
			} else {
				writeFileT(t, filepath.Join(dir, "a.sv"), "`define USE\nmodule a;\nendmodule\n")
			}
			waitForModule(t, s, "used", true)
			if c.missing {
				writeFileT(t, header, "module h1;\nendmodule\n")
			}
			waitForModule(t, s, "h1", true)
			waitForTree(t, s, header)
			writeFileT(t, header, "module h2_changed;\nendmodule\n")
			waitForModule(t, s, "h2_changed", true)
		})
	}
}

func hasTree(s *Server, path string) bool {
	return slices.ContainsFunc(s.index.Snapshot().Files, func(f *ast.File) bool { return f.Path == pathToURI(path) })
}

// waitForTree waits for the file at path to have been scanned for itself.
func waitForTree(t *testing.T, s *Server, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !hasTree(s, path) {
		if time.Now().After(deadline) {
			t.Fatalf("%s has no parse tree", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A file that is dropped while the macro timer's refresh is scanning it stays
// dropped, whether a reading drops it or the watcher.
func TestFileDroppedWhileTheMacroTimerScansIt(t *testing.T) {
	for _, how := range []string{"not listed any more", "deleted"} {
		t.Run(how, func(t *testing.T) {
			s, dir, d := unwatchedWorkspace(t)
			top, leaf := filepath.Join(dir, "top.f"), filepath.Join(dir, "leaf.sv")
			writeFileT(t, top, "extra.sv\nleaf.sv\n")
			writeFileT(t, leaf, "module leaf;\nendmodule\n`ifdef USE\n`endif\n")
			armed := make(chan struct{}, 8)
			s.watchArmed = func() { armed <- struct{}{} }
			startReading(t, s, d)
			waitArmed(t, armed)
			scanning := make(chan struct{})
			afterScanOf(t, s, leaf, func() {
				if how == "deleted" {
					removeT(t, leaf)
				} else {
					writeFileT(t, top, "extra.sv\n")
				}
				// The scan is written last if the drop can overtake it.
				for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
					if _, ok := s.index.Lookup("leaf"); !ok {
						break
					}
				}
				close(scanning)
			})
			writeFileT(t, filepath.Join(dir, "extra.sv"), "`define USE\nmodule extra;\nendmodule\n")
			<-scanning
			waitForModule(t, s, "leaf", false)
			s.syncMu.Lock() // the refresh has ended
			defer s.syncMu.Unlock()
			if _, ok := s.index.Lookup("leaf"); ok {
				t.Error("leaf.sv is back in the index")
			}
		})
	}
}

// A header that only another header's own scan reaches is scanned by the
// reading itself. That scan has other macros than the including file, here a
// library's, which shares none.
func TestHeaderReachedOnlyFromAHeader(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	writeFileT(t, filepath.Join(dir, "top.f"), "-v lib.sv\n")
	writeFileT(t, filepath.Join(dir, "lib.sv"), "`define IN_LIB\n`include \"outer.svh\"\n")
	writeFileT(t, filepath.Join(dir, "outer.svh"), "`ifndef IN_LIB\n`include \"inner.svh\"\n`endif\n")
	writeFileT(t, filepath.Join(dir, "inner.svh"), "module inner;\nendmodule\n")
	s.rebuildIndex(t.Context(), d, nil)
	if !hasTree(s, filepath.Join(dir, "inner.svh")) {
		t.Error("inner.svh was not scanned")
	}
}

// A header of a file that is open in the editor but not the workspace's does
// not become the workspace's either.
func TestHeaderOfAnUnlistedFile(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	header := filepath.Join(dir, "own.svh")
	writeFileT(t, header, "module in_header;\nendmodule\n")
	armed := make(chan struct{}, 8)
	s.watchArmed = func() { armed <- struct{}{} }
	startReading(t, s, d)
	waitArmed(t, armed)
	openText(t, s, pathToURI(filepath.Join(dir, "unlisted.sv")), "`include \"own.svh\"\n")
	waitForModule(t, s, "in_header", true)
	// By the second change the batch of the first has ended, and with it
	// whatever the scan above asked for.
	for _, module := range []string{"first", "second", "third"} {
		writeFileT(t, filepath.Join(dir, "leaf.sv"), "module "+module+";\nendmodule\n")
		waitForModule(t, s, module, true)
	}
	if hasTree(s, header) {
		t.Error("own.svh was scanned for itself")
	}
}

// A header whose name is written otherwise in a URI is found when it appears,
// at first and after its deletion was handled.
func TestHeaderWithAnEscapedNameAppears(t *testing.T) {
	for _, name := range []string{"my defs.svh", "d\u00e9fs.svh", "a#b.svh", "a%b.svh", "a%20b.svh", "a?b.svh"} {
		t.Run(name, func(t *testing.T) {
			s, dir, d := unwatchedWorkspace(t)
			header := filepath.Join(dir, name)
			writeFileT(t, filepath.Join(dir, "leaf.sv"), "`include \""+name+"\"\n`ifdef FOUND\nmodule found;\nendmodule\n`endif\n")
			armed := make(chan struct{}, 8)
			s.watchArmed = func() { armed <- struct{}{} }
			startReading(t, s, d)
			waitArmed(t, armed)
			writeFileT(t, header, "`define FOUND\n")
			waitForModule(t, s, "found", true)
			removeT(t, header)
			waitForModule(t, s, "found", false)
			writeFileT(t, header, "`define FOUND\n// back\n")
			waitForModule(t, s, "found", true)
		})
	}
}

// A listed file that was open while the workspace was read, and is closed and
// then changes on disk before it is watched, is read again.
func TestOpenFileClosedAndChangedBeforeWatching(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	leaf := filepath.Join(dir, "leaf.sv")
	openText(t, s, pathToURI(leaf), "module leaf;\nendmodule\n")
	d.beforeWatch = func() {
		if err := s.TextDocumentDidClose(nil, &protocol.DidCloseTextDocumentParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: pathToURI(leaf)},
		}); err != nil {
			t.Error(err)
		}
		writeFileT(t, leaf, "module rewritten;\nendmodule\n")
	}
	startReading(t, s, d)
	waitForModule(t, s, "rewritten", true)
}

// An include that is still being typed and cannot name a file yet has nothing
// watched: ".." would have the whole parent directory watched.
func TestUnfinishedIncludeIsNotLookedFor(t *testing.T) {
	s, dir, _ := unwatchedWorkspace(t)
	s.index.SetIncludeResolverFactory(newBufferedIncludeResolverFactory([]string{dir}, s.includes, s.openText))
	for _, name := range []string{".", "..", "/", "../", "../..", "sub/", "sub/.", "/usr/"} {
		s.index.SetFile(pathToURI(filepath.Join(dir, "leaf.sv")), "`include \""+name+"\"\n")
		h := headerWatch{s: s, includeDirs: []string{dir}, looked: map[string]bool{}}
		h.look(t.Context(), func(watched string) { t.Errorf("%q: %s is watched", name, watched) }, map[string]bool{})
	}
	s.index.SetFile(pathToURI(filepath.Join(dir, "leaf.sv")), "`include \"../h\"\n")
	h := headerWatch{s: s, looked: map[string]bool{}}
	watched := 0
	h.look(t.Context(), func(string) { watched++ }, map[string]bool{})
	if watched != 1 {
		t.Errorf("%d directories watched for a name that may be a file's, want 1", watched)
	}
}

// An edit's scan that missed a header is written after the header's creation
// was handled, and is still made good.
func TestHeaderCreatedWhileAnEditIsScanned(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	leaf := pathToURI(filepath.Join(dir, "leaf.sv"))
	text := "`include \"late.svh\"\n`ifdef LATE\nmodule late;\nendmodule\n`endif\n"
	armed := make(chan struct{}, 8)
	s.watchArmed = func() { armed <- struct{}{} }
	startReading(t, s, d)
	waitArmed(t, armed)
	openText(t, s, leaf, text)
	for _, module := range []string{"first", "second", "third"} { // until the header has been looked for
		writeFileT(t, filepath.Join(dir, "top.sv"), "module "+module+";\nendmodule\n")
		waitForModule(t, s, module, true)
	}
	var called atomic.Bool
	hook := func(uri string) {
		if uri == leaf && called.CompareAndSwap(false, true) {
			writeFileT(t, filepath.Join(dir, "late.svh"), "`define LATE\n")
			waitForModule(t, s, "late", true)
		}
	}
	s.index.SetAfterScanHook(hook)
	t.Cleanup(func() { s.index.SetAfterScanHook(nil) })
	changeWhole(t, s, leaf, 2, text+"// edited\n")
	waitForModule(t, s, "late", true)
}

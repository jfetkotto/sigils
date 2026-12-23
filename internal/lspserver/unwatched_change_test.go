package lspserver

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfetkotto/sigils/internal/sv"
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

// afterScanOf calls f once, after the next scan of path and before the scan is
// written to the index.
func afterScanOf(t *testing.T, path string, f func()) {
	t.Helper()
	want := pathToURI(path)
	var once sync.Once
	hook := func(uri string) {
		if uri == want {
			once.Do(f)
		}
	}
	sv.AfterScanHook.Store(&hook)
	t.Cleanup(func() { sv.AfterScanHook.Store(nil) })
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

func startReading(t *testing.T, s *Server, d *unwatchedDiscoverer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.indexAndWatch(ctx, d)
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
	afterScanOf(t, filepath.Join(dir, "top.sv"), func() { writeFileT(t, filepath.Join(dir, "defs.svh"), "\n") })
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
	afterScanOf(t, filepath.Join(dir, "top.sv"), func() { removeT(t, defs) })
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
	afterScanOf(t, filepath.Join(dir, "top.sv"), func() { removeT(t, defs) })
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
	afterScanOf(t, filepath.Join(dir, "first.sv"), func() { removeT(t, filepath.Join(dir, "mac.sv")) })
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
					afterScanOf(t, filepath.Join(dir, "first.sv"), func() { removeT(t, mac) })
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
	sv.AfterScanHook.Store(&hook)
	t.Cleanup(func() { sv.AfterScanHook.Store(nil) })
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
				afterScanOf(t, filepath.Join(dir, "leaf.sv"), func() { renameT(t, defs, defs+".away") })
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
	afterScanOf(t, filepath.Join(dir, "top.sv"), func() { renameT(t, leaf, leaf+".away") })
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

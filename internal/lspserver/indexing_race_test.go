package lspserver

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfetkotto/sigils/internal/sv"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// holdFixture is a workspace of top.sv, whose include directory inc holds
// defs.svh, being read by a server whose reading waits for release. loose.sv
// is beside top.sv but not in the workspace.
type holdFixture struct {
	h                       *semanticHarness
	d                       *heldDiscoverer
	dir, topPath, loosePath string
	top, loose              string
	topURI, looseURI        string
}

func newHoldFixture(t *testing.T, extra ...workspace.SourceFile) *holdFixture {
	t.Helper()
	f := &holdFixture{
		top:   "`include \"defs.svh\"\nmodule top;\n  logic [`WIDTH-1:0] x;\nendmodule\n",
		loose: "`include \"defs.svh\"\nmodule loose;\n  logic [`WIDTH-1:0] y;\nendmodule\n",
	}
	f.dir = t.TempDir()
	inc := filepath.Join(f.dir, "inc")
	if err := os.Mkdir(inc, 0o755); err != nil {
		t.Fatal(err)
	}
	f.topPath, f.loosePath = filepath.Join(f.dir, "top.sv"), filepath.Join(f.dir, "loose.sv")
	writeFileT(t, filepath.Join(inc, "defs.svh"), "`define WIDTH 8\n")
	writeFileT(t, f.topPath, f.top)
	writeFileT(t, f.loosePath, f.loose)
	f.topURI, f.looseURI = pathToURI(f.topPath), pathToURI(f.loosePath)

	f.h = newSemanticHarness(t)
	f.h.s.semScopedAfter = time.Hour // every pass is the full one, so one pass answers each wait
	files := append([]workspace.SourceFile{{LogicalPath: f.topPath, ResolvedPath: evalSymT(t, f.topPath)}}, extra...)
	f.d = newHeldDiscoverer(files...)
	f.d.pendingIncludeDirs = []string{evalSymT(t, inc)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.h.s.indexAndWatch(ctx, f.d)
	<-f.d.entered
	return f
}

// release lets the reading go on, and waits for the semantic pass that
// endIndexing schedules once the hold has ended.
func (f *holdFixture) release(t *testing.T) {
	t.Helper()
	close(f.d.release)
	f.h.wait(t)
}

// pauseScan makes the next scan of uri stop, after scanning and before
// writing, until the returned proceed is called; paused is closed when it
// stops.
func pauseScan(t *testing.T, uri string) (paused <-chan struct{}, proceed func()) {
	t.Helper()
	stopped, resume := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	hook := func(u string) {
		if u == uri && armed.CompareAndSwap(true, false) {
			close(stopped)
			<-resume
		}
	}
	sv.AfterScanHook.Store(&hook)
	t.Cleanup(func() { sv.AfterScanHook.Store(nil) })
	var once sync.Once
	proceed = func() { once.Do(func() { close(resume) }) }
	t.Cleanup(proceed)
	return stopped, proceed
}

// A document whose open began before the workspace's include directories were
// set up, and whose scan is written after the reading has scanned it with
// them, ends with the scan that has them, in the workspace or not.
func TestOpenScannedBeforeSetupIsScannedAgain(t *testing.T) {
	for _, inWorkspace := range []bool{true, false} {
		f := newHoldFixture(t)
		uri, text := f.looseURI, f.loose
		if inWorkspace {
			uri, text = f.topURI, f.top
		}
		paused, proceed := pauseScan(t, uri)
		var wg sync.WaitGroup
		wg.Go(func() { openText(t, f.h.s, uri, text) })
		<-paused
		f.release(t)
		proceed()
		wg.Wait()
		if ds := f.h.s.index.Diagnostics(uri); len(ds) > 0 {
			t.Errorf("in workspace %v: the index holds %v", inWorkspace, ds)
		}
		if ds := f.h.diagnostics(uri); len(ds) > 0 {
			t.Errorf("in workspace %v: the client was left with %v", inWorkspace, ds)
		}
	}
}

// A document opened and closed during the hold is scanned again from disk
// when the hold ends. If it is opened again while that scan runs, the buffer
// it was opened with is what the index ends with.
func TestReopenDuringReleaseKeepsBuffer(t *testing.T) {
	f := newHoldFixture(t)
	openText(t, f.h.s, f.looseURI, f.loose)
	closeDoc(t, f.h.s, f.looseURI)
	paused, proceed := pauseScan(t, f.looseURI)
	close(f.d.release)
	<-paused // the release's scan of loose.sv from disk
	const edited = "module loose;\n  wire q = ;\nendmodule\n"
	openText(t, f.h.s, f.looseURI, edited)
	proceed()
	f.h.wait(t)
	if !f.h.s.index.ScanIsCurrent(f.looseURI, edited) {
		t.Error("the index does not hold the open buffer")
	}
	if len(f.h.s.index.Diagnostics(f.looseURI)) == 0 {
		t.Error("the index lost the open buffer's syntax error")
	}
	if len(f.h.diagnostics(f.looseURI)) == 0 {
		t.Error("the client was not shown the open buffer's syntax error")
	}
}

// A file that is not on disk, opened and closed during the hold, keeps the
// text it was closed with, scanned with the configuration, as it does when
// opened and closed later.
func TestUnsavedFileClosedDuringHold(t *testing.T) {
	f := newHoldFixture(t)
	uri := pathToURI(filepath.Join(f.dir, "unsaved.sv"))
	openText(t, f.h.s, uri, f.loose)
	closeDoc(t, f.h.s, uri)
	f.release(t)
	if !f.h.s.index.ScanIsCurrent(uri, f.loose) {
		t.Error("the index does not hold the closed text scanned with the configuration")
	}
	if ds := f.h.s.index.Diagnostics(uri); len(ds) > 0 {
		t.Errorf("the index holds %v", ds)
	}
	if ds := f.h.diagnostics(uri); len(ds) > 0 {
		t.Errorf("the client was left with %v", ds)
	}
}

// A reference file's syntax errors are shown only while it is open. One
// opened and closed during the hold is not shown them when the hold ends.
func TestClosedReferenceFileNotShownAtRelease(t *testing.T) {
	const ref = "module r;\n  wire q = ;\nendmodule\n"
	dir := t.TempDir()
	refPath := filepath.Join(dir, "ref.sv")
	writeFileT(t, refPath, ref)
	f := newHoldFixture(t, workspace.SourceFile{LogicalPath: refPath, ResolvedPath: evalSymT(t, refPath), Reference: true})
	uri := pathToURI(refPath)
	openText(t, f.h.s, uri, ref)
	closeDoc(t, f.h.s, uri)
	f.release(t)
	if len(f.h.s.index.Diagnostics(uri)) == 0 {
		t.Fatal("expected the reference file's syntax error in the index")
	}
	if ds := f.h.diagnostics(uri); len(ds) > 0 {
		t.Errorf("the closed reference file was shown %v", ds)
	}
}

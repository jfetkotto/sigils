package lspserver

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/sv"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// rereadDiscoverer is a workspace read again when its filelist changes. Its
// second reading finds second rather than files (when set), and with
// holdRoots its second Roots call closes entered and waits for release, as a
// slow filelist being read again would.
type rereadDiscoverer struct {
	fakeDiscoverer
	second    []workspace.SourceFile
	holdRoots bool
	roots     atomic.Int32
	entered   chan struct{}
	release   chan struct{}
	releaseMu sync.Once
}

func (d *rereadDiscoverer) Roots(ctx context.Context) ([]workspace.Root, error) {
	if d.roots.Add(1) == 2 && d.holdRoots {
		close(d.entered)
		<-d.release
	}
	return d.fakeDiscoverer.Roots(ctx)
}

func (d *rereadDiscoverer) Files(ctx context.Context, root workspace.Root) ([]workspace.SourceFile, error) {
	if d.roots.Load() >= 2 && d.second != nil {
		return d.second, nil
	}
	return d.fakeDiscoverer.Files(ctx, root)
}

func (d *rereadDiscoverer) letGo() { d.releaseMu.Do(func() { close(d.release) }) }

// startRereadable reads the workspace d describes, waits for the pass the
// reading ends with and for the watches on it, and returns a function that
// changes its filelist, which makes the workspace be read again.
func startRereadable(t *testing.T, h *semanticHarness, d *rereadDiscoverer) (changeFilelist func()) {
	t.Helper()
	filelist := filepath.Join(t.TempDir(), "files.f")
	writeFileT(t, filelist, "a\n")
	filelist = evalSymT(t, filelist)
	d.visitedFilelists = []string{filelist}
	d.entered, d.release = make(chan struct{}), make(chan struct{})
	t.Cleanup(d.letGo)

	armed := make(chan struct{}, 4)
	h.s.watchDebounce = time.Millisecond
	h.s.watchArmed = func() { armed <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.s.indexAndWatch(ctx, d)
	h.wait(t) // the pass endIndexing schedules
	select {
	case <-armed:
	case <-time.After(5 * time.Second):
		t.Fatal("the workspace's files were not watched")
	}
	return func() { writeFileT(t, filelist, "b\n") }
}

func changeWhole(t *testing.T, s *Server, uri string, version int32, text string) {
	t.Helper()
	if err := s.TextDocumentDidChange(nil, &protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri}, Version: version},
		ContentChanges: []any{protocol.TextDocumentContentChangeEventWhole{Text: text}},
	}); err != nil {
		t.Fatal(err)
	}
}

// Reading a filelist again does not change the index until it has been read,
// so while it is read the workspace is whole and an edit gets its pass.
func TestRereadDiscoveryLeavesPassesRunning(t *testing.T) {
	const top = "module top;\nendmodule\n"
	path := filepath.Join(t.TempDir(), "top.sv")
	writeFileT(t, path, top)
	uri := pathToURI(path)

	h := newSemanticHarness(t)
	h.s.semScopedAfter = time.Hour // every pass is the full one, so one pass answers each wait
	d := &rereadDiscoverer{holdRoots: true}
	d.files = []workspace.SourceFile{{LogicalPath: path, ResolvedPath: evalSymT(t, path)}}
	changeFilelist := startRereadable(t, h, d)
	openText(t, h.s, uri, top)

	changeFilelist()
	<-d.entered
	if n := h.s.indexingCount(); n != 0 {
		t.Errorf("while the filelist was read again, %d readings were counted, want 0", n)
	}
	changeWhole(t, h.s, uri, 2, "module top;\n  nosuch u();\nendmodule\n")
	h.wait(t)
	if codes := diagnosticCodes(h.diagnostics(uri)); !slices.Contains(codes, "unknown-module") {
		t.Errorf("the edit made while the filelist was read again was shown %v", codes)
	}

	d.letGo()
	h.wait(t) // the pass endIndexing schedules
	if n := h.s.indexingCount(); n != 0 {
		t.Fatalf("once the reading ended, %d were counted, want 0", n)
	}
}

// Once a reading starts to change the index, no pass runs until it ends: two
// files that swap the module each defines are never both shown defining it.
func TestRereadScanHoldsPasses(t *testing.T) {
	const x, y = "module x;\nendmodule\n", "module y;\nendmodule\n"
	dir := t.TempDir()
	aPath, bPath := filepath.Join(dir, "a.sv"), filepath.Join(dir, "b.sv")
	writeFileT(t, aPath, x)
	writeFileT(t, bPath, y)
	aURI, bURI := pathToURI(aPath), pathToURI(bPath)
	aDisk, bDisk := evalSymT(t, aPath), evalSymT(t, bPath)

	h := newSemanticHarness(t)
	h.s.semScopedAfter = time.Hour
	var mu sync.Mutex
	var seen []string // every code published for a.sv or b.sv
	h.s.setNotify(func(method string, params any) {
		if p, ok := params.(protocol.PublishDiagnosticsParams); ok {
			h.mu.Lock()
			h.last[p.URI] = p.Diagnostics
			h.mu.Unlock()
			mu.Lock()
			seen = append(seen, diagnosticCodes(p.Diagnostics)...)
			mu.Unlock()
		}
	})
	// b.sv comes first, so that it can be written while a.sv is held even
	// when the reading scans one file at a time.
	d := &rereadDiscoverer{
		second: []workspace.SourceFile{{LogicalPath: bPath, ResolvedPath: aDisk}, {LogicalPath: aPath, ResolvedPath: bDisk}},
	}
	d.files = []workspace.SourceFile{{LogicalPath: bPath, ResolvedPath: bDisk}, {LogicalPath: aPath, ResolvedPath: aDisk}}
	changeFilelist := startRereadable(t, h, d)

	// a.sv's scan in the second reading waits, once b.sv holds module x too.
	paused, resume := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	hook := func(u string) {
		if u != aURI || !armed.CompareAndSwap(true, false) {
			return
		}
		deadline := time.Now().Add(5 * time.Second)
		for !h.s.index.ScanIsCurrent(bURI, x) && time.Now().Before(deadline) {
			runtime.Gosched()
		}
		close(paused)
		<-resume
	}
	sv.AfterScanHook.Store(&hook)
	t.Cleanup(func() { sv.AfterScanHook.Store(nil) })
	var once sync.Once
	proceed := func() { once.Do(func() { close(resume) }) }
	t.Cleanup(proceed)

	changeFilelist()
	<-paused
	if !h.s.index.ScanIsCurrent(bURI, x) {
		t.Fatal("b.sv was not read again before a.sv")
	}
	if n := h.s.indexingCount(); n != 1 {
		t.Errorf("while the files were scanned again, %d readings were counted, want 1", n)
	}
	h.s.refreshSemantic() // as a timer armed earlier would
	select {
	case <-h.done:
		t.Error("a semantic pass ran while the workspace was being read again")
	default:
	}
	proceed()
	h.wait(t) // the pass endIndexing schedules

	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(seen, "duplicate-definition") {
		t.Errorf("swapping the modules of two files published %v", seen)
	}
}

// rereadBig reads a workspace of more than bootstrapFiles files, opening
// top.sv if open, then makes the workspace count as slow (so passes are scoped)
// and reads it again. The second reading adds the module top.sv instantiates,
// and other.sv, a closed file with an error. It returns what was published for
// the two files from the reading again until its first pass ended: "top:" or
// "other:" and the codes, and "|" at the end of the pass.
func rereadBig(t *testing.T, open bool) (*semanticHarness, []string) {
	t.Helper()
	dir := t.TempDir()
	source := func(name, text string) workspace.SourceFile {
		path := filepath.Join(dir, name)
		writeFileT(t, path, text)
		return workspace.SourceFile{LogicalPath: path, ResolvedPath: evalSymT(t, path)}
	}
	const top = "module top;\n  leaf u();\nendmodule\n"
	topFile := source("top.sv", top)
	files := []workspace.SourceFile{topFile}
	for i := 0; i < bootstrapFiles+10; i++ {
		files = append(files, source(fmt.Sprintf("f%03d.sv", i), fmt.Sprintf("module m%03d(input a, output b);\n  assign b = a;\nendmodule\n", i)))
	}
	other := source("other.sv", "module other(input x);\n  assign x = 1'b0;\nendmodule\n")
	second := append(slices.Clone(files), source("leaf.sv", "module leaf;\nendmodule\n"), other)
	topURI, otherURI := pathToURI(topFile.LogicalPath), pathToURI(other.LogicalPath)

	h := newSemanticHarness(t)
	h.s.semScopedAfter = time.Hour // until the reading again, every pass is the full one
	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	h.s.semanticDone = func() {
		record("|")
		h.done <- struct{}{}
	}
	h.s.setNotify(func(method string, params any) {
		p, ok := params.(protocol.PublishDiagnosticsParams)
		if !ok {
			return
		}
		h.mu.Lock()
		h.last[p.URI] = p.Diagnostics
		h.mu.Unlock()
		switch p.URI {
		case topURI:
			record(fmt.Sprintf("top:%v", diagnosticCodes(p.Diagnostics)))
		case otherURI:
			record(fmt.Sprintf("other:%v", diagnosticCodes(p.Diagnostics)))
		}
	})
	d := &rereadDiscoverer{second: second}
	d.files = files
	changeFilelist := startRereadable(t, h, d)
	if open {
		openText(t, h.s, topURI, top) // as read, so it is not scanned again and no pass follows
	}
	if codes := diagnosticCodes(h.diagnostics(topURI)); !slices.Contains(codes, "unknown-module") {
		t.Fatalf("before the reading again, top.sv was shown %v", codes)
	}

	// From here the workspace counts as slow, so later passes are scoped. A
	// full pass armed on a timer would not come within the test.
	h.s.mu.Lock()
	h.s.semScopedAfter, h.s.semFullDelay = 0, time.Hour
	h.s.mu.Unlock()
	mu.Lock()
	from := len(events)
	mu.Unlock()
	changeFilelist()
	h.wait(t) // the pass endIndexing schedules

	mu.Lock()
	defer mu.Unlock()
	return h, slices.Clone(events[from:])
}

// After a reading again that changes most of a big workspace, as on the first
// reading, the pass answers for the open documents and then at once for the
// rest: the full pass waits for no timer, since a reading is not an edit.
func TestRereadAnswersOpenDocumentsFirst(t *testing.T) {
	h, got := rereadBig(t, true)
	want := []string{"top:[]", "other:[assign-to-input]", "|"}
	if !slices.Equal(got, want) {
		t.Errorf("after the reading again, published %q, want %q", got, want)
	}
	if h.s.fullPassPending() {
		t.Error("the full pass was armed on a timer, not run")
	}
}

// With no document open, a reading again of a big workspace makes one full
// pass, not a pass scoped to every file it changed and then a full one.
func TestRereadWithNoOpenDocumentMakesOneFullPass(t *testing.T) {
	h, got := rereadBig(t, false)
	if len(got) == 0 {
		t.Fatal("nothing was recorded")
	}
	// A full pass publishes in no particular order.
	slices.Sort(got[:len(got)-1])
	want := []string{"other:[assign-to-input]", "top:[]", "|"}
	if !slices.Equal(got, want) {
		t.Errorf("after the reading again, published %q, want %q", got, want)
	}
	if h.s.fullPassPending() {
		t.Error("the pass was a scoped one, with the full pass armed after it")
	}
}

func (s *Server) fullPassPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.semFullPending
}

func diagnosticCodes(ds []protocol.Diagnostic) []string {
	codes := []string{}
	for _, d := range ds {
		if d.Code != nil {
			if c, ok := d.Code.Value.(string); ok {
				codes = append(codes, c)
			}
		}
	}
	return codes
}

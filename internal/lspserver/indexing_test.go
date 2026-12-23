package lspserver

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// heldDiscoverer is a workspace whose files are not known until release is
// closed, as with a large filelist still being read. entered is closed once
// the indexer has asked for them.
type heldDiscoverer struct {
	fakeDiscoverer
	entered, release chan struct{}
	once             sync.Once
}

func newHeldDiscoverer(files ...workspace.SourceFile) *heldDiscoverer {
	d := &heldDiscoverer{entered: make(chan struct{}), release: make(chan struct{})}
	d.files = files
	return d
}

func (d *heldDiscoverer) Roots(ctx context.Context) ([]workspace.Root, error) {
	d.once.Do(func() { close(d.entered) })
	<-d.release
	return d.fakeDiscoverer.Roots(ctx)
}

func (s *Server) indexingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.indexing
}

// A document opened while the workspace is still being read is not checked
// against the part read so far: the modules it instantiates are not missing,
// only not read yet. Whenever it is opened, it ends with the same diagnostics.
func TestOpenDuringIndexingGetsNoProvisionalDiagnostics(t *testing.T) {
	const top = "module top(input logic a, output b);\n  initial a = 1'b0;\n  leaf l(a, b);\nendmodule\n"
	dir := t.TempDir()
	topPath, leafPath := filepath.Join(dir, "top.sv"), filepath.Join(dir, "leaf.sv")
	writeFileT(t, topPath, top)
	writeFileT(t, leafPath, "module leaf(input a, output b);\n  assign b = a;\nendmodule\n")
	src := func(path string) workspace.SourceFile {
		return workspace.SourceFile{LogicalPath: path, ResolvedPath: evalSymT(t, path)}
	}
	uri := pathToURI(topPath)

	final := map[bool][]string{}
	for _, early := range []bool{true, false} {
		h := newSemanticHarness(t)
		h.s.semScopedAfter = time.Hour // every pass is the full one, so one pass answers each wait
		var mu sync.Mutex
		var seen [][]string // every list published for top.sv, as codes
		h.s.setNotify(func(method string, params any) {
			p, ok := params.(protocol.PublishDiagnosticsParams)
			if !ok || p.URI != uri {
				return
			}
			codes := []string{}
			for _, d := range p.Diagnostics {
				if d.Code != nil {
					codes = append(codes, d.Code.Value.(string))
				}
			}
			mu.Lock()
			seen = append(seen, codes)
			mu.Unlock()
		})

		d := newHeldDiscoverer(src(topPath), src(leafPath))
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		h.s.indexAndWatch(ctx, d)
		<-d.entered
		if early {
			openText(t, h.s, uri, top)
			h.s.mu.Lock()
			armed := h.s.semTimer != nil
			h.s.mu.Unlock()
			if armed {
				t.Error("a semantic pass was scheduled while the workspace was still being read")
			}
			// As a timer armed before the reading began would.
			h.s.refreshSemantic()
			select {
			case <-h.done:
				t.Error("a semantic pass ran over a workspace that was still being read")
			default:
			}
		}
		close(d.release)
		h.wait(t) // the pass endIndexing schedules
		if !early {
			// The text is what the index read from disk, so opening it
			// changes nothing and runs no pass: what the pass above
			// published stands. The debounce is long enough that a timer
			// the open armed is still waiting when it is looked at.
			h.s.mu.Lock()
			h.s.semanticDebounce = time.Hour
			h.s.mu.Unlock()
			gen := h.s.index.ASTGeneration()
			openText(t, h.s, uri, top)
			if got := h.s.index.ASTGeneration(); got != gen {
				t.Errorf("opening the text read from disk moved the generation from %d to %d", gen, got)
			}
			h.s.mu.Lock()
			armed := h.s.semTimer != nil && h.s.semTimer.Stop()
			marked := h.s.semDirty[uri]
			h.s.mu.Unlock()
			if armed || marked {
				t.Errorf("opening the text read from disk scheduled a semantic pass (timer armed %v, marked %v)", armed, marked)
			}
		}

		mu.Lock()
		for _, codes := range seen {
			if slices.Contains(codes, "unknown-module") {
				t.Errorf("early=%v: top.sv was shown %v, for a module that is in the workspace", early, codes)
			}
		}
		if len(seen) > 0 {
			final[early] = seen[len(seen)-1]
		}
		mu.Unlock()
	}
	if len(final[true]) == 0 || !slices.Equal(final[true], final[false]) {
		t.Fatalf("opened early, top.sv ends with %v; opened late, with %v", final[true], final[false])
	}
}

// indexAndWatch closes the gate before it returns and opens it again once
// every reading has ended, also when a second Initialize starts another and
// cancels the first.
func TestIndexingGateIsBalanced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.sv")
	writeFileT(t, path, "module m;\nendmodule\n")
	file := workspace.SourceFile{LogicalPath: path, ResolvedPath: evalSymT(t, path)}

	h := newSemanticHarness(t)
	first, second := newHeldDiscoverer(file), newHeldDiscoverer(file)
	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	t.Cleanup(cancel1)
	t.Cleanup(cancel2)

	h.s.indexAndWatch(ctx1, first)
	if n := h.s.indexingCount(); n != 1 {
		t.Fatalf("after indexAndWatch returned, %d readings were counted, want 1", n)
	}
	h.s.indexAndWatch(ctx2, second)
	if n := h.s.indexingCount(); n != 2 {
		t.Fatalf("after a second indexAndWatch, %d readings were counted, want 2", n)
	}
	<-first.entered
	<-second.entered
	cancel1()
	close(first.release)
	close(second.release)
	// Only the end that brings the count to zero schedules a pass.
	h.wait(t)
	if n := h.s.indexingCount(); n != 0 {
		t.Fatalf("once both readings ended, %d were counted, want 0", n)
	}
}

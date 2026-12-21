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

func (d *heldDiscoverer) Roots(ctx context.Context) ([]workspace.Root, error) {
	d.once.Do(func() { close(d.entered) })
	<-d.release
	return d.fakeDiscoverer.Roots(ctx)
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
		h.s.semFullDelay = 20 * time.Millisecond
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

		d := &heldDiscoverer{entered: make(chan struct{}), release: make(chan struct{})}
		d.files = []workspace.SourceFile{src(topPath), src(leafPath)}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		h.s.beginIndexing() // as Initialize does
		go h.s.indexAndWatch(ctx, d)
		<-d.entered
		if early {
			openText(t, h.s, uri, top)
			select {
			case <-h.done:
				t.Error("a semantic pass ran over a workspace that was still being read")
			case <-time.After(20 * h.s.semanticDebounce):
			}
		}
		close(d.release)
		h.wait(t)
		if !early {
			openText(t, h.s, uri, top)
			h.wait(t)
		}
		// Let any pass still to come finish.
		for quiet := false; !quiet; {
			select {
			case <-h.done:
			case <-time.After(40 * h.s.semanticDebounce):
				quiet = true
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

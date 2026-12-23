package lspserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// A document opened before the workspace's include directories and macros are
// known is not shown the errors of a parse without them: an `include that
// cannot be found yet, and the expressions that use what it defines. Whenever
// it is opened, it ends with the same diagnostics. loose.sv is not in the
// workspace, so no scan of the workspace reads it again.
func TestOpenDuringIndexingGetsNoProvisionalSyntaxErrors(t *testing.T) {
	const top = "`include \"defs.svh\"\nmodule top;\n  logic [`WIDTH-1:0] x;\nendmodule\n"
	const loose = "`include \"defs.svh\"\nmodule loose;\n  logic [`WIDTH-1:0] y;\nendmodule\n"
	dir := t.TempDir()
	inc := filepath.Join(dir, "inc")
	topPath, loosePath := filepath.Join(dir, "top.sv"), filepath.Join(dir, "loose.sv")
	if err := os.Mkdir(inc, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, filepath.Join(inc, "defs.svh"), "`define WIDTH 8\n")
	writeFileT(t, topPath, top)
	writeFileT(t, loosePath, loose)
	uris := map[string]string{pathToURI(topPath): top, pathToURI(loosePath): loose}

	final := map[bool]map[string][]string{}
	for _, early := range []bool{true, false} {
		h := newSemanticHarness(t)
		h.s.semScopedAfter = time.Hour // every pass is the full one, so one pass answers each wait
		var mu sync.Mutex
		seen := map[string][][]string{} // every list published for each file, as messages
		h.s.setNotify(func(method string, params any) {
			p, ok := params.(protocol.PublishDiagnosticsParams)
			if _, watched := uris[p.URI]; !ok || !watched {
				return
			}
			msgs := []string{}
			for _, d := range p.Diagnostics {
				msgs = append(msgs, fmt.Sprintf("%d:%d %s", d.Range.Start.Line, d.Range.Start.Character, d.Message))
			}
			mu.Lock()
			seen[p.URI] = append(seen[p.URI], msgs)
			mu.Unlock()
		})

		d := newHeldDiscoverer(workspace.SourceFile{LogicalPath: topPath, ResolvedPath: evalSymT(t, topPath)})
		d.pendingIncludeDirs = []string{evalSymT(t, inc)}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		h.s.indexAndWatch(ctx, d)
		<-d.entered
		if early {
			for uri, text := range uris {
				openText(t, h.s, uri, text)
			}
		}
		close(d.release)
		h.wait(t) // the pass endIndexing schedules
		if !early {
			for uri, text := range uris {
				openText(t, h.s, uri, text)
			}
		}

		mu.Lock()
		final[early] = map[string][]string{}
		for uri, lists := range seen {
			for _, msgs := range lists {
				if len(msgs) > 0 {
					t.Errorf("early=%v: %s was shown %v", early, filepath.Base(uri), msgs)
				}
			}
			final[early][uri] = lists[len(lists)-1]
		}
		mu.Unlock()
		for uri := range uris {
			if ds := h.s.index.Diagnostics(uri); len(ds) > 0 {
				t.Errorf("early=%v: the index holds %v for %s", early, ds, filepath.Base(uri))
			}
		}
	}
	for uri := range uris {
		if !slices.Equal(final[true][uri], final[false][uri]) {
			t.Errorf("opened early, %s ends with %v; opened late, with %v", filepath.Base(uri), final[true][uri], final[false][uri])
		}
	}
}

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
// it is opened, or opened and closed, it ends with the same diagnostics. Only
// top.sv is in the workspace: loose.sv is not, and frag.svh is reached only
// through top.sv's `include, after the header that defines WIDTH.
func TestOpenDuringIndexingGetsNoProvisionalSyntaxErrors(t *testing.T) {
	const defs = "`define WIDTH 8\n"
	const frag = "assign z = '0;\nlogic [`WIDTH-1:0] w;\n"
	const top = "`include \"defs.svh\"\nmodule top;\n  logic z;\n  `include \"frag.svh\"\n  logic [`WIDTH-1:0] x;\nendmodule\n"
	const loose = "`include \"defs.svh\"\nmodule loose;\n  logic [`WIDTH-1:0] y;\nendmodule\n"
	dir := t.TempDir()
	inc := filepath.Join(dir, "inc")
	if err := os.Mkdir(inc, 0o755); err != nil {
		t.Fatal(err)
	}
	topPath, loosePath, fragPath := filepath.Join(dir, "top.sv"), filepath.Join(dir, "loose.sv"), filepath.Join(inc, "frag.svh")
	writeFileT(t, filepath.Join(inc, "defs.svh"), defs)
	writeFileT(t, fragPath, frag)
	writeFileT(t, topPath, top)
	writeFileT(t, loosePath, loose)
	fragPath = evalSymT(t, fragPath) // the path the include resolver reports
	texts := map[string]string{pathToURI(topPath): top, pathToURI(loosePath): loose, pathToURI(fragPath): frag}

	// Each case opens these files, and then closes the ones in closed.
	cases := []struct {
		name           string
		opened, closed []string
	}{
		{"open", []string{topPath, loosePath}, nil},
		{"open and close", []string{loosePath}, []string{loosePath}},
		{"open an included header", []string{fragPath}, nil},
	}
	for _, c := range cases {
		final := map[bool]map[string][]string{}
		for _, early := range []bool{true, false} {
			h := newSemanticHarness(t)
			h.s.semScopedAfter = time.Hour // every pass is the full one, so one pass answers each wait
			var mu sync.Mutex
			seen := map[string][][]string{} // every list published for each file, as messages
			h.s.setNotify(func(method string, params any) {
				p, ok := params.(protocol.PublishDiagnosticsParams)
				if _, watched := texts[p.URI]; !ok || !watched {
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
			act := func() {
				for _, path := range c.opened {
					uri := pathToURI(path)
					openText(t, h.s, uri, texts[uri])
				}
				for _, path := range c.closed {
					closeDoc(t, h.s, pathToURI(path))
				}
			}

			d := newHeldDiscoverer(workspace.SourceFile{LogicalPath: topPath, ResolvedPath: evalSymT(t, topPath)})
			d.pendingIncludeDirs = []string{evalSymT(t, inc)}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			h.s.indexAndWatch(ctx, d)
			<-d.entered
			if early {
				act()
			}
			close(d.release)
			h.wait(t) // the pass endIndexing schedules, once the hold has ended
			if !early {
				act()
			}

			mu.Lock()
			final[early] = map[string][]string{}
			for uri, lists := range seen {
				for _, msgs := range lists {
					if len(msgs) > 0 {
						t.Errorf("%s, early=%v: %s was shown %v", c.name, early, filepath.Base(uri), msgs)
					}
				}
				final[early][uri] = lists[len(lists)-1]
			}
			mu.Unlock()
			for uri := range texts {
				if ds := h.s.index.Diagnostics(uri); len(ds) > 0 {
					t.Errorf("%s, early=%v: the index holds %v for %s", c.name, early, ds, filepath.Base(uri))
				}
			}
			cancel()
		}
		for uri := range texts {
			if !slices.Equal(final[true][uri], final[false][uri]) {
				t.Errorf("%s: opened early, %s ends with %v; opened late, with %v", c.name, filepath.Base(uri), final[true][uri], final[false][uri])
			}
		}
	}
}

package lspserver

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/document"
	"github.com/jfetkotto/sigils/internal/workspace"
)

func waitDiscards(t testing.TB, s *Server) {
	t.Helper()
	s.mu.Lock()
	w := s.discards
	s.mu.Unlock()
	if w != nil {
		select {
		case <-w.done:
		case <-time.After(10 * time.Second):
			t.Fatal("discard worker did not finish")
		}
	}
}

func discardServer(t *testing.T) (*Server, string, string) {
	dir := t.TempDir()
	h := filepath.Join(dir, "defs.svh")
	b := filepath.Join(dir, "b.sv")
	writeFileT(t, h, "")
	const text = "`include \"defs.svh\"\nmodule old_b; endmodule\n"
	writeFileT(t, b, text)
	s := newTestServer()
	s.index.SetIncludeResolverFactory(newBufferedIncludeResolverFactory(nil, s.includes, s.openText))
	openText(t, s, pathToURI(h), "`define EXTRA\n")
	s.index.SetFile(pathToURI(b), text)
	return s, pathToURI(h), b
}

// A watcher batch that has already begun must finish before a discard
// reads a dependent, or a slow scan can restore its old declarations.
func TestDiscardWaitsForWatcher(t *testing.T) {
	s, h, b := discardServer(t)
	s.syncMu.Lock()
	scanned := make(chan struct{}, 1)
	s.index.SetAfterScanHook(func(uri string) {
		if uri == pathToURI(b) {
			select {
			case scanned <- struct{}{}:
			default:
			}
		}
	})
	closeDoc(t, s, h)
	select {
	case <-scanned:
		t.Error("discard scanned during a watcher batch")
	default:
	}
	writeFileT(t, b, "module new_b; endmodule\n")
	s.syncFromDisk(b, b)
	s.syncMu.Unlock()
	waitDiscards(t, s)
	if _, ok := s.index.Lookup("new_b"); !ok {
		t.Error("lost the watcher update")
	}
}

func TestDiscardPreservesNewerBuffer(t *testing.T) {
	s, h, b := discardServer(t)
	uri := pathToURI(b)
	openText(t, s, uri, "`include \"defs.svh\"\nmodule old_b; endmodule\n")
	s.index.SetAfterScanHook(func(file string) {
		if file == uri {
			s.index.SetAfterScanHook(nil)
			closeDoc(t, s, uri)
			openText(t, s, uri, "module new_b; endmodule\n")
		}
	})
	closeDoc(t, s, h)
	waitDiscards(t, s)
	if _, ok := s.index.Lookup("new_b"); !ok {
		t.Error("discard overwrote the newer buffer")
	}
}

func BenchmarkDiscardHeader(b *testing.B) {
	for _, stale := range []bool{false, true} {
		b.Run(fmt.Sprintf("stale=%t", stale), func(b *testing.B) {
			dir := b.TempDir()
			s := newTestServer()
			s.index.SetIncludeResolverFactory(newBufferedIncludeResolverFactory(nil, s.includes, s.openText))
			hdr := filepath.Join(dir, "hdr.svh")
			if err := os.WriteFile(hdr, nil, 0600); err != nil {
				b.Fatal(err)
			}
			uri := pathToURI(hdr)
			sources := map[string]string{}
			for i := range benchFiles {
				path := filepath.Join(dir, fmt.Sprintf("blk%d.sv", i))
				var src strings.Builder
				src.WriteString("`include \"hdr.svh\"\n")
				for j := range 10 {
					src.WriteString(benchModule(i*10 + j))
				}
				if err := os.WriteFile(path, []byte(src.String()), 0600); err != nil {
					b.Fatal(err)
				}
				sources[pathToURI(path)] = src.String()
			}
			var latency time.Duration
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				b.StopTimer()
				if stale {
					s.docs.Open(document.URI(uri), "systemverilog", 1, "`define EXTRA\n")
				}
				if stale || i == 0 {
					for file, text := range sources {
						s.index.SetFile(file, text)
					}
				}
				if !stale {
					s.docs.Open(document.URI(uri), "systemverilog", 1, "`define EXTRA\n")
				}
				s.index.SetFile(uri, "`define EXTRA\n")
				b.StartTimer()
				start := time.Now()
				if err := s.TextDocumentDidClose(nil, &protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}); err != nil {
					b.Fatal(err)
				}
				latency += time.Since(start)
				waitDiscards(b, s)
			}
			b.ReportMetric(float64(latency.Nanoseconds())/float64(b.N), "ns/close")
		})
	}
}

// A watcher event arriving mid-scan must take effect after the scan.
func TestWatcherWaitsForDiscard(t *testing.T) {
	s, h, b := discardServer(t)
	started, release := make(chan struct{}), make(chan struct{})
	s.index.SetAfterScanHook(func(uri string) {
		if uri == pathToURI(b) {
			s.index.SetAfterScanHook(nil)
			close(started)
			<-release
		}
	})
	closeDoc(t, s, h)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no dependent scan")
	}
	writeFileT(t, b, "module new_b; endmodule\n")
	if s.syncMu.TryLock() {
		s.syncMu.Unlock()
		t.Error("dependent scan outside syncMu")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.syncMu.Lock()
		defer s.syncMu.Unlock()
		s.syncFromDisk(b, b)
	}()
	close(release)
	<-done
	waitDiscards(t, s)
	if _, ok := s.index.Lookup("new_b"); !ok {
		t.Error("lost newer disk contents")
	}
}

func TestDiscardSkipsCurrentDependents(t *testing.T) {
	s, h, b := discardServer(t)
	// The file was last scanned against the text on disk.
	s.docs.Close(document.URI(h))
	s.reindexURI(pathToURI(b))
	s.docs.Open(document.URI(h), "systemverilog", 1, "`define EXTRA\n")
	s.index.SetAfterScanHook(func(uri string) {
		if uri == pathToURI(b) {
			t.Error("reparsed an unchanged dependent")
		}
	})
	closeDoc(t, s, h)
	waitDiscards(t, s)
}

func TestDiscardReopenedHeader(t *testing.T) {
	s, h, b := discardServer(t)
	const src = "`include \"defs.svh\"\n`ifdef REOPENED\nmodule reopened; endmodule\n`endif\n"
	writeFileT(t, b, src)
	s.index.SetFile(pathToURI(b), src)
	s.index.SetAfterScanHook(func(uri string) {
		if uri == pathToURI(b) {
			s.index.SetAfterScanHook(nil)
			openText(t, s, h, "`define REOPENED\n")
		}
	})
	closeDoc(t, s, h)
	waitDiscards(t, s)
	if _, ok := s.index.Lookup("reopened"); !ok {
		t.Error("did not retry with reopened header")
	}
}

func TestDiscardCoalescesAndCancels(t *testing.T) {
	s, h, b := discardServer(t)
	s.syncMu.Lock()
	s.index.SetAfterScanHook(func(uri string) {
		if uri == pathToURI(b) {
			t.Error("scan after shutdown")
		}
	})
	closeDoc(t, s, h)
	openText(t, s, h, "`define AGAIN\n")
	closeDoc(t, s, h)
	s.mu.Lock()
	w := s.discards
	if w == nil || len(w.pending) != 1 {
		t.Error("expected one pending header")
	}
	s.mu.Unlock()
	_ = s.Shutdown(nil)
	s.syncMu.Unlock()
	if w != nil {
		<-w.done
	}
}

func TestDiscardRechecksDependentsAfterRebuild(t *testing.T) {
	s, d, prev, uri := filelistServer(t, workspace.Config{}, map[string]string{
		"top.f":    "a.sv\nb.sv\n",
		"defs.svh": "",
		"a.sv":     "`include \"defs.svh\"\n",
		"b.sv":     "`include \"defs.svh\"\nmodule b; endmodule\n",
	})
	openText(t, s, uri("defs.svh"), "`define EXTRA\n")
	s.rebuildIndex(t.Context(), d, prev)
	s.syncMu.Lock()
	closeDoc(t, s, uri("defs.svh"))
	s.index.RemoveFile(uri("b.sv"))
	s.syncMu.Unlock()
	waitDiscards(t, s)
	if _, ok := s.index.Lookup("b"); ok {
		t.Error("discard restored a file removed from the index")
	}
}

func TestDiscardFirstIncluderWatcherConflict(t *testing.T) {
	s, _, _, uri := filelistServer(t, workspace.Config{}, map[string]string{
		"top.f":    "a.sv\n",
		"defs.svh": "",
		"a.sv":     "`include \"defs.svh\"\nmodule old_a; endmodule\n",
	})
	openText(t, s, uri("defs.svh"), "`define EXTRA\n")
	a, _ := uriToPath(uri("a.sv"))
	s.index.SetAfterScanHook(func(file string) {
		if file == uri("a.sv") {
			s.index.SetAfterScanHook(nil)
			writeFileT(t, a, "module new_a; endmodule\n")
			s.syncMu.Lock()
			s.syncFromDisk(a, a)
			s.syncMu.Unlock()
		}
	})
	closeDoc(t, s, uri("defs.svh"))
	waitDiscards(t, s)
	if _, ok := s.index.Lookup("new_a"); !ok {
		t.Error("immediate rescan lost a watcher update")
	}
}

// Stopping a timer cannot recall a scan whose callback is already running.
func TestDiscardDuringIncluderTimer(t *testing.T) {
	s, _, _, uri := filelistServer(t, workspace.Config{}, map[string]string{
		"top.f":    "a.sv\n",
		"defs.svh": "",
		"a.sv":     "`include \"defs.svh\"\n`ifdef EXTRA\nmodule extra; endmodule\n`endif\n",
	})
	h := uri("defs.svh")
	openText(t, s, h, "`define EXTRA\n")
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.index.SetAfterScanHook(func(file string) {
		if file == uri("a.sv") {
			s.index.SetAfterScanHook(nil)
			close(started)
			<-release
		}
	})
	s.includerDebounce = time.Millisecond
	s.includerDone = func() { close(done) }
	s.scheduleIncluder(h)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no includer scan")
	}
	closeDoc(t, s, h)
	waitDiscards(t, s)
	close(release)
	<-done
	if _, ok := s.index.Lookup("extra"); ok {
		t.Error("timer restored the discarded edit")
	}
	waitDiscards(t, s)
}

// Discarding k rescans b, which also writes h under a different set of
// macros from h's first includer z. Even when k's own first includer c
// is restored, the editor must keep seeing h as z reads it.
func TestDiscardRestoresOtherSharedHeader(t *testing.T) {
	const header = "`ifdef B_SIDE\npackage from_b; endpackage\n`else\npackage from_a; endpackage\n`endif\n"
	for _, tc := range []struct {
		name, files string
		both        bool
	}{
		{"secondary", "z.sv\nc.sv\nb.sv\n", false},
		{"immediate", "z.sv\nb.sv\n", false},
		{"coalesced", "z.sv\nb.sv\nc.sv\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, d, prev, uri := filelistServer(t, workspace.Config{}, map[string]string{
				"top.f": tc.files,
				"z.sv":  "`include \"h.svh\"\nmodule z; endmodule\n",
				"b.sv":  "`include \"k.svh\"\n`define B_SIDE\n`include \"h.svh\"\n`undef B_SIDE\nmodule b; endmodule\n",
				"c.sv":  "`include \"k.svh\"\nmodule c; endmodule\n",
				"h.svh": header,
				"k.svh": "package k; endpackage\n",
			})
			openText(t, s, uri("k.svh"), "// k")
			s.rebuildIndex(t.Context(), d, prev)
			text := header
			if tc.both {
				text += "// h"
			}
			openText(t, s, uri("h.svh"), text)
			if got := declared(s, uri("h.svh")); !slices.Equal(got, []string{"from_a"}) {
				t.Fatalf("before discard got %v", got)
			}
			s.syncMu.Lock()
			if tc.both {
				closeDoc(t, s, uri("h.svh"))
			}
			closeDoc(t, s, uri("k.svh"))
			s.syncMu.Unlock()
			waitDiscards(t, s)
			if got := declared(s, uri("h.svh")); !slices.Equal(got, []string{"from_a"}) {
				t.Fatalf("after discard got %v", got)
			}
		})
	}
}

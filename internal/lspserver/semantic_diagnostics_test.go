package lspserver

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/workspace"
)

// semanticHarness is a server whose semantic pass runs after a few
// milliseconds and reports each completed run on done, with the diagnostics
// it published collected under a lock (the pass runs on a timer goroutine).
type semanticHarness struct {
	s    *Server
	done chan struct{}

	mu   sync.Mutex
	last map[string][]protocol.Diagnostic
}

func newSemanticHarness(t *testing.T) *semanticHarness {
	t.Helper()
	h := &semanticHarness{s: newTestServer(), done: make(chan struct{}, 16), last: map[string][]protocol.Diagnostic{}}
	h.s.semanticDebounce = 5 * time.Millisecond
	h.s.semanticDone = func() { h.done <- struct{}{} }
	h.s.setNotify(func(method string, params any) {
		if p, ok := params.(protocol.PublishDiagnosticsParams); ok {
			h.mu.Lock()
			h.last[p.URI] = p.Diagnostics
			h.mu.Unlock()
		}
	})
	return h
}

// set indexes the text and waits for the semantic pass it triggers.
func (h *semanticHarness) set(t *testing.T, uri, text string) {
	t.Helper()
	h.s.publishDiagnostics(h.s.index.SetFile(uri, text))
	h.wait(t)
}

func (h *semanticHarness) wait(t *testing.T) {
	t.Helper()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the semantic pass did not run")
	}
}

func (h *semanticHarness) diagnostics(uri string) []protocol.Diagnostic {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last[uri]
}

// An input variable cannot be driven from inside (LRM 23.3.3). A continuous
// assignment to an input net is only a warning, so this uses a procedural one.
const inputDriven = "module m(input logic a);\n  initial a = 1'b0;\nendmodule\n"

func TestSemanticDiagnosticsArePublishedAndCleared(t *testing.T) {
	h := newSemanticHarness(t)
	h.set(t, "file:///m.sv", inputDriven)
	diags := h.diagnostics("file:///m.sv")
	if len(diags) != 1 {
		t.Fatalf("expected one semantic diagnostic, got %+v", diags)
	}
	d := diags[0]
	if d.Range.Start.Line != 1 || *d.Severity != protocol.DiagnosticSeverityError || d.Code == nil || d.Code.Value != "assign-to-input" {
		t.Fatalf("unexpected diagnostic: %+v", d)
	}

	h.set(t, "file:///m.sv", "module m(output a);\n  assign a = 1'b0;\nendmodule\n")
	if got := h.diagnostics("file:///m.sv"); len(got) != 0 {
		t.Fatalf("the diagnostic should have been cleared, got %+v", got)
	}
}

// A change in one file can fix or break another, so the other file's
// diagnostics follow.
func TestSemanticDiagnosticsFollowOtherFiles(t *testing.T) {
	h := newSemanticHarness(t)
	h.set(t, "file:///top.sv", "module top;\n  leaf u();\nendmodule\n")
	if got := h.diagnostics("file:///top.sv"); len(got) == 0 {
		t.Fatal("expected an unknown module diagnostic while leaf is undefined")
	}
	h.set(t, "file:///leaf.sv", "module leaf;\nendmodule\n")
	if got := h.diagnostics("file:///top.sv"); len(got) != 0 {
		t.Fatalf("defining leaf should clear top's diagnostic, got %+v", got)
	}
}

func TestSemanticDiagnosticsSkipFilesThatDoNotParse(t *testing.T) {
	h := newSemanticHarness(t)
	h.set(t, "file:///bad.sv", "module m(input a);\n  assign a = 1'b0 + ;\nendmodule\n")
	for _, d := range h.diagnostics("file:///bad.sv") {
		if d.Code != nil {
			t.Fatalf("a file with syntax errors should show only those, got %+v", d)
		}
	}
}

func TestSemanticDiagnosticsCanBeTurnedOff(t *testing.T) {
	h := newSemanticHarness(t)
	off := false
	h.s.cfg.SemanticDiagnostics = &off
	h.s.publishDiagnostics(h.s.index.SetFile("file:///m.sv", inputDriven))
	select {
	case <-h.done:
		t.Fatal("the semantic pass ran although it is turned off")
	case <-time.After(100 * time.Millisecond):
	}
	if got := h.diagnostics("file:///m.sv"); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

// Rapid edits collapse into one run.
func TestSemanticDiagnosticsAreDebounced(t *testing.T) {
	h := newSemanticHarness(t)
	h.s.semanticDebounce = 50 * time.Millisecond
	for i := 0; i < 5; i++ {
		h.s.publishDiagnostics(h.s.index.SetFile("file:///m.sv", inputDriven))
	}
	h.wait(t)
	select {
	case <-h.done:
		t.Fatal("more than one run for a burst of edits")
	case <-time.After(150 * time.Millisecond):
	}
}

const unusedSpare = "module m(input a, output b);\n  logic spare;\n  assign b = a;\nendmodule\n"

func TestLintFindingsArePublishedWithTheirSeverity(t *testing.T) {
	h := newSemanticHarness(t)
	h.s.sem.SetLint(h.s.lintConfig(h.s.cfg))
	h.set(t, "file:///m.sv", unusedSpare)
	diags := h.diagnostics("file:///m.sv")
	if len(diags) != 1 || diags[0].Code == nil || diags[0].Code.Value != "unused-signal" || *diags[0].Severity != protocol.DiagnosticSeverityWarning {
		t.Fatalf("got %+v", diags)
	}
}

func TestLintSuppressionCommentReachesTheClient(t *testing.T) {
	h := newSemanticHarness(t)
	h.s.sem.SetLint(h.s.lintConfig(h.s.cfg))
	h.set(t, "file:///m.sv", "module m(input a, output b);\n  logic spare; // svparse: disable=unused-signal\n  assign b = a;\nendmodule\n")
	if got := h.diagnostics("file:///m.sv"); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestLintSettings(t *testing.T) {
	h := newSemanticHarness(t)
	off := false
	if h.s.lintConfig(workspace.Config{Lint: &workspace.LintSettings{Enabled: &off}}) != nil {
		t.Error("lint.enabled=false should turn lint off")
	}
	cfg := h.s.lintConfig(workspace.Config{Lint: &workspace.LintSettings{Rules: map[string]string{"unused-signal": "off"}, Ignore: []string{"third_party/**"}}})
	if cfg == nil || cfg.Rules["unused-signal"] != "off" || len(cfg.Ignore) != 1 {
		t.Errorf("got %+v", cfg)
	}
	bad := h.s.lintConfig(workspace.Config{Lint: &workspace.LintSettings{Rules: map[string]string{"no-such-rule": "off"}}})
	if bad == nil || len(bad.Rules) != 0 {
		t.Errorf("an invalid setting should fall back to the defaults, got %+v", bad)
	}
}

// scopedHarness is a server that takes the scoped path as soon as it has done
// one full pass, and brings the full pass back after a short quiet time.
func scopedHarness(t *testing.T) *semanticHarness {
	h := newSemanticHarness(t)
	h.s.semScopedAfter = 0
	h.s.semFullDelay = 60 * time.Millisecond
	return h
}

func TestScopedPassUpdatesOnlyTheChangedFile(t *testing.T) {
	h := scopedHarness(t)
	h.set(t, "file:///a.sv", "module a(input x);\n  assign x = 1'b0;\nendmodule\n")
	h.set(t, "file:///b.sv", "module b(input y);\n  assign y = 1'b0;\nendmodule\n")
	// Both files have the assign-to-input error after the first (full) passes.
	for _, uri := range []string{"file:///a.sv", "file:///b.sv"} {
		if got := h.diagnostics(uri); len(got) != 1 {
			t.Fatalf("%s: %+v", uri, got)
		}
	}
	h.wait(t) // the full pass that follows the scoped one for b.sv
	h.s.mu.Lock()
	full := h.s.semHaveFull
	h.s.mu.Unlock()
	if !full {
		t.Fatal("no full pass recorded")
	}

	// Fix a.sv only: its error clears from the scoped pass, b.sv is left as it is.
	h.s.publishDiagnostics(h.s.index.SetFile("file:///a.sv", "module a(output x);\n  assign x = 1'b0;\nendmodule\n"))
	h.wait(t)
	if got := h.diagnostics("file:///a.sv"); len(got) != 0 {
		t.Fatalf("a.sv should be clean, got %+v", got)
	}
	if got := h.diagnostics("file:///b.sv"); len(got) != 1 {
		t.Fatalf("b.sv should keep its error, got %+v", got)
	}
	h.wait(t) // the full pass
}

// A change in one file can fix a problem in another; the scoped pass leaves
// that other file alone and the full pass that follows corrects it.
func TestFullPassFollowsAScopedOneAndRefreshesOtherFiles(t *testing.T) {
	h := scopedHarness(t)
	h.set(t, "file:///top.sv", "module top;\n  leaf u();\nendmodule\n")
	if got := h.diagnostics("file:///top.sv"); len(got) == 0 {
		t.Fatal("expected unknown module while leaf is undefined")
	}
	h.s.publishDiagnostics(h.s.index.SetFile("file:///leaf.sv", "module leaf;\nendmodule\n"))
	h.wait(t) // scoped: leaf.sv only
	h.wait(t) // full: top.sv refreshed
	if got := h.diagnostics("file:///top.sv"); len(got) != 0 {
		t.Fatalf("top.sv should be clean after the full pass, got %+v", got)
	}
}

func TestSmallWorkspacesKeepTheFullPass(t *testing.T) {
	h := newSemanticHarness(t) // the default threshold: a tiny workspace is fast
	h.set(t, "file:///a.sv", "module a(input x);\n  assign x = 1'b0;\nendmodule\n")
	h.s.publishDiagnostics(h.s.index.SetFile("file:///a.sv", "module a(output x);\n  assign x = 1'b0;\nendmodule\n"))
	h.wait(t)
	h.s.mu.Lock()
	pending := h.s.semFullPending
	h.s.mu.Unlock()
	if pending {
		t.Fatal("a fast workspace should not arm a follow-up full pass")
	}
}

// While a big workspace is first indexed every file counts as changed; the
// first pass answers for the open documents, then at once for the rest: the
// full pass waits for no timer, since a reading is not an edit.
func TestFirstPassOfABigWorkspaceAnswersForOpenDocumentsFirst(t *testing.T) {
	h := newSemanticHarness(t)
	h.s.semanticDebounce = 300 * time.Millisecond // indexing finishes well inside it
	h.s.semFullDelay = time.Hour                  // a full pass armed on a timer would not come within the test
	openText(t, h.s, "file:///open.sv", "module open_m(input x);\n  assign x = 1'b0;\nendmodule\n")
	var touched []string
	touched = append(touched, h.s.index.SetFile("file:///open.sv", "module open_m(input x);\n  assign x = 1'b0;\nendmodule\n")...)
	touched = append(touched, h.s.index.SetFile("file:///closed.sv", "module closed_m(input x);\n  assign x = 1'b0;\nendmodule\n")...)
	for i := 0; i < bootstrapFiles+10; i++ {
		touched = append(touched, h.s.index.SetFile(fmt.Sprintf("file:///f%03d.sv", i), fmt.Sprintf("module m%03d(input a, output b);\n  assign b = a;\nendmodule\n", i))...)
	}
	h.s.publishDiagnostics(touched)
	h.wait(t)
	for _, uri := range []string{"file:///open.sv", "file:///closed.sv"} {
		if got := h.diagnostics(uri); len(got) != 1 {
			t.Errorf("%s: got %+v", uri, got)
		}
	}
	h.s.mu.Lock()
	pending, armed := h.s.semFullPending, h.s.semFullTimer != nil
	h.s.mu.Unlock()
	if pending || armed {
		t.Fatal("the full pass was armed on a timer, not run")
	}
}

// An edit during the full pass that follows the open documents' pass ends it,
// and is answered as any edit is: by a pass scoped to the edited file, with
// the full pass armed for semFullDelay after it, not by a full pass at once.
// The clock is synctest's, so the delays cost nothing.
func TestEditDuringTheFollowUpFullPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const openURI, userURI = "file:///open.sv", "file:///user.sv"
		h := newSemanticHarness(t)
		var mu sync.Mutex
		var events []string // "open:" or "user:" and the codes published, "|" at the end of each pass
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
			if p, ok := params.(protocol.PublishDiagnosticsParams); ok && (p.URI == openURI || p.URI == userURI) {
				record(fmt.Sprintf("%s:%v", p.URI[len("file:///"):len(p.URI)-len(".sv")], diagnosticCodes(p.Diagnostics)))
			}
		})
		entered, release := make(chan struct{}), make(chan struct{})
		var first atomic.Bool
		first.Store(true)
		hook := func(full bool) {
			if full && first.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
		}
		h.s.sem.SetPassHook(hook)
		t.Cleanup(func() { h.s.sem.SetPassHook(nil) })

		openText(t, h.s, openURI, "module leaf(input a);\nendmodule\n")
		touched := h.s.index.SetFile(userURI, "module user;\n  logic x;\n  leaf l(.a(x));\nendmodule\n")
		for i := 0; i < bootstrapFiles+10; i++ {
			touched = append(touched, h.s.index.SetFile(fmt.Sprintf("file:///f%03d.sv", i), fmt.Sprintf("module m%03d(input a, output b);\n  assign b = a;\nendmodule\n", i))...)
		}
		h.s.publishDiagnostics(touched)

		<-entered // the full pass that follows the open document's
		mu.Lock()
		from := len(events)
		mu.Unlock()
		changeWhole(t, h.s, openURI, 2, "module leaf(input b);\n  initial b = 1'b0;\nendmodule\n")
		edited := time.Now()
		close(release)
		h.wait(t) // the first pass, its full part ended by the edit
		h.wait(t) // the edit's pass
		h.s.mu.Lock()
		forced, pending := h.s.semForceFull, h.s.semFullPending
		h.s.mu.Unlock()
		if forced || !pending {
			t.Errorf("after the edit's pass: semForceFull %v, semFullPending %v; want a scoped pass with the full pass armed", forced, pending)
		}
		mu.Lock()
		afterEdit := slices.Clone(events[from:])
		mu.Unlock()
		if want := []string{"|", "open:[assign-to-input]", "|"}; !slices.Equal(afterEdit, want) {
			t.Errorf("up to the edit's pass, published %q, want %q", afterEdit, want)
		}

		h.wait(t) // the full pass
		if elapsed := time.Since(edited); elapsed < h.s.semFullDelay {
			t.Errorf("the full pass came %v after the edit, want at least %v", elapsed, h.s.semFullDelay)
		}
		mu.Lock()
		full := slices.Clone(events[from+len(afterEdit):])
		mu.Unlock()
		if want := []string{"user:[unknown-port]", "|"}; !slices.Equal(full, want) {
			t.Errorf("the full pass published %q, want %q", full, want)
		}
	})
}

// After shutdown there is no more to answer: a full pass waiting for its timer
// does not run, one already running is ended and publishes nothing, and a timer
// that had fired by then starts none. The clock is synctest's.
func TestShutdownEndsTheSemanticPasses(t *testing.T) {
	const uri = "file:///m.sv"
	shutdown := func(t *testing.T, h *semanticHarness) {
		t.Helper()
		if err := h.s.Shutdown(nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newSemanticHarness(t)
			h.set(t, uri, "module m(input logic a);\nendmodule\n")
			h.s.mu.Lock()
			h.s.semScopedAfter = -1
			h.s.mu.Unlock()
			h.set(t, uri, inputDriven)
			h.s.mu.Lock()
			pending := h.s.semFullPending
			h.s.mu.Unlock()
			if !pending {
				t.Fatal("the full pass is not waiting for its timer")
			}
			var passes atomic.Int32
			h.s.sem.SetPassHook(func(bool) { passes.Add(1) })
			shutdown(t, h)
			time.Sleep(time.Hour)
			synctest.Wait()
			// As a timer that fired as the shutdown was handled would.
			h.s.index.SetFile(uri, inputDriven+"// edited\n")
			h.s.refreshSemantic()
			if n := passes.Load(); n != 0 {
				t.Errorf("%d passes ran after shutdown", n)
			}
		})
	})
	t.Run("running", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newSemanticHarness(t)
			var passes atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			h.s.sem.SetPassHook(func(bool) {
				if passes.Add(1) == 1 {
					close(entered)
					<-release
				}
			})
			h.s.publishDiagnostics(h.s.index.SetFile(uri, inputDriven))
			<-entered
			shutdown(t, h)
			close(release)
			h.wait(t)
			time.Sleep(time.Hour)
			synctest.Wait()
			if got := h.diagnostics(uri); len(got) != 0 {
				t.Errorf("the pass running at shutdown published %v", diagnosticCodes(got))
			}
			if n := passes.Load(); n != 1 {
				t.Errorf("%d passes ran, want only the one running at shutdown", n)
			}
		})
	})
}

// A cache hit must not convince the scheduler that a slow workspace is
// cheap enough for a full pass on every edit.
func TestCachedFullPassKeepsScopedEdits(t *testing.T) {
	for _, scoped := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			const uri = "file:///m.sv"
			h := newSemanticHarness(t)
			h.s.sem.SetPassHook(func(full bool) {
				if full {
					time.Sleep(defaultScopedAfter + time.Millisecond)
				}
			})
			h.s.index.SetFile(uri, inputDriven)
			if scoped {
				h.s.refreshScoped(map[string]bool{uri: true}, false)
			}
			h.s.refreshFull(scoped)
			h.s.refreshFull(false) // the same generation, already checked
			h.set(t, uri, inputDriven+"\n")
			h.s.mu.Lock()
			pending := h.s.semFullPending
			h.s.mu.Unlock()
			if !pending {
				t.Fatalf("scoped first %v: the edit ran a full pass after a cached result", scoped)
			}
		})
	}
}

// Typing as the delayed full pass starts should still answer the edited
// file first. The dependent's error can wait until typing stops.
func TestEditCancelsDelayedFullPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const leaf, user = "file:///leaf.sv", "file:///user.sv"
		h := newSemanticHarness(t)
		h.s.semScopedAfter = -1 // even a full pass taking no virtual time is slow
		openText(t, h.s, leaf, "module leaf(input a); endmodule\n")
		h.set(t, user, "module user; logic x; leaf l(.a(x)); endmodule\n")

		entered, release := make(chan struct{}), make(chan struct{})
		h.s.sem.SetPassHook(func(full bool) {
			if full {
				close(entered)
				<-release
			}
		})
		changeWhole(t, h.s, leaf, 2, "module leaf(input a); endmodule\n\n")
		h.wait(t) // scoped
		<-entered
		h.s.sem.SetPassHook(nil)
		changeWhole(t, h.s, leaf, 3, "module leaf(input b); initial b = 1'b0; endmodule\n")
		close(release)
		h.wait(t) // cancelled full pass
		h.wait(t) // edit
		if got := diagnosticCodes(h.diagnostics(leaf)); !slices.Equal(got, []string{"assign-to-input"}) {
			t.Fatalf("edited file got %v", got)
		}
		if got := diagnosticCodes(h.diagnostics(user)); len(got) != 0 {
			t.Fatalf("edit ran a full pass, dependent got %v", got)
		}
		h.wait(t) // delayed full pass
		if got := diagnosticCodes(h.diagnostics(user)); !slices.Equal(got, []string{"unknown-port"}) {
			t.Fatalf("dependent got %v after typing stopped", got)
		}
	})
}

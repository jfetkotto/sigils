package lspserver

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	protocol "github.com/tliron/glsp/protocol_3_16"

	"github.com/jfetkotto/sigils/internal/semantic"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// limitHarness is a semantic harness that records every message the client
// is sent and counts the passes, whose PassHook makes them take slow (a
// fake-clock duration) while it is set.
type limitHarness struct {
	*semanticHarness
	passes atomic.Int32
	slow   atomic.Int64

	msgMu sync.Mutex
	msgs  []string // "log:", "show:" and the message, "pub:" and the file
}

func newLimitHarness(t *testing.T) *limitHarness {
	h := &limitHarness{semanticHarness: newSemanticHarness(t)}
	h.s.setNotify(func(method string, params any) {
		var e string
		switch p := params.(type) {
		case protocol.PublishDiagnosticsParams:
			h.mu.Lock()
			h.last[p.URI] = p.Diagnostics
			h.mu.Unlock()
			e = "pub:" + p.URI
		case *protocol.LogMessageParams:
			e = "log:" + p.Message
		case *protocol.ShowMessageParams:
			e = "show:" + p.Message
		default:
			e = method
		}
		h.msgMu.Lock()
		h.msgs = append(h.msgs, e)
		h.msgMu.Unlock()
	})
	hook := func(bool) {
		h.passes.Add(1)
		if d := time.Duration(h.slow.Load()); d > 0 {
			time.Sleep(d)
		}
	}
	semantic.PassHook.Store(&hook)
	t.Cleanup(func() { semantic.PassHook.Store(nil) })
	return h
}

// since returns the messages sent from index from on, by kind ("log", "show",
// "pub").
func (h *limitHarness) since(from int) map[string]int {
	h.msgMu.Lock()
	defer h.msgMu.Unlock()
	out := map[string]int{}
	for _, m := range h.msgs[from:] {
		out[m[:strings.Index(m, ":")]]++
	}
	return out
}

func (h *limitHarness) mark() int {
	h.msgMu.Lock()
	defer h.msgMu.Unlock()
	return len(h.msgs)
}

// A pass that runs past the time limit is given up as an edit would end it:
// nothing is published, the diagnostics already shown stay, the user is told
// once that it is slow and once that it was given up, and no pass runs again
// until the workspace changes, after which it is checked again. Each kind of
// pass is given up in turn: the full pass, one scoped to the edited file, and
// the full pass that follows the open documents' pass after many files
// changed at once (which must not arm the full pass either). The clock is
// synctest's, so the hours cost nothing.
func TestPassPastTheTimeLimit(t *testing.T) {
	for _, kind := range []string{"full", "scoped", "followUp"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const uri = "file:///m.sv"
				h := newLimitHarness(t)
				h.s.setPassLimit(workspace.Config{})
				openText(t, h.s, uri, inputDriven)
				<-h.done
				if got := diagnosticCodes(h.diagnostics(uri)); !slices.Equal(got, []string{"assign-to-input"}) {
					t.Fatalf("before: %v", got)
				}

				from, passes := h.mark(), h.passes.Load()
				switch kind {
				case "full":
					h.slow.Store(int64(time.Hour))
					changeWhole(t, h.s, uri, 2, inputDriven+"// edited\n")
				case "scoped":
					h.s.mu.Lock()
					h.s.semScopedAfter = -1
					h.s.mu.Unlock()
					h.slow.Store(int64(time.Hour))
					changeWhole(t, h.s, uri, 2, inputDriven+"// edited\n")
				case "followUp":
					h.s.mu.Lock()
					h.s.semScopedAfter = -1 // so many files changed answers the open document first
					h.s.mu.Unlock()
					var touched []string
					for i := range bootstrapFiles + 10 {
						touched = append(touched, h.s.index.SetFile(fmt.Sprintf("file:///f%03d.sv", i), fmt.Sprintf("module f%03d;\nendmodule\n", i))...)
					}
					// The open document's pass is quick; the full pass after it is slow.
					hook := func(full bool) {
						h.passes.Add(1)
						if full {
							time.Sleep(time.Hour)
						}
					}
					semantic.PassHook.Store(&hook)
					h.s.publishDiagnostics(touched)
				}
				<-h.done
				time.Sleep(5 * time.Hour) // time for any retry, timer or loop
				synctest.Wait()

				h.s.mu.Lock()
				pending, forced := h.s.semFullPending, h.s.semForceFull
				h.s.mu.Unlock()
				if pending || forced {
					t.Errorf("after the pass was given up: semFullPending %v, semForceFull %v", pending, forced)
				}
				select {
				case <-h.done:
					t.Fatal("a pass ran again after the pass was given up, with no change")
				default:
				}
				want := int32(1)
				if kind == "followUp" {
					want = 2 // the open documents' pass, then the full pass
				}
				if n := h.passes.Load() - passes; n != want {
					t.Errorf("%d passes ran, want %d", n, want)
				}
				if got := h.since(from); got["log"] != 1 || got["show"] != 1 || (kind != "followUp" && got["pub"] != 0) {
					t.Errorf("sent %v, want one log, one show, and no diagnostics", got)
				}
				if got := diagnosticCodes(h.diagnostics(uri)); !slices.Equal(got, []string{"assign-to-input"}) {
					t.Errorf("the diagnostics already shown were not kept: %v", got)
				}

				// A change to the workspace checks it again.
				semantic.PassHook.Store(nil)
				h.slow.Store(0)
				changeWhole(t, h.s, uri, 3, "module m(input logic a);\nendmodule\n")
				<-h.done
				if got := diagnosticCodes(h.diagnostics(uri)); len(got) != 0 {
					t.Errorf("after the change: %v", got)
				}
			})
		})
	}
}

// The message that a pass was given up names the limit that applied and
// where it came from, and how to raise it or turn it off.
func TestGiveUpMessageNamesTheLimit(t *testing.T) {
	str := func(v string) *string { return &v }
	def, _ := workspace.Config{}.SemanticTimeLimitValue()
	for _, tc := range []struct {
		name  string
		cfg   workspace.Config
		limit string
		from  string
	}{
		{"default", workspace.Config{}, def.String(), "(the default limit)"},
		{"workspace", workspace.Config{SemanticTimeLimit: str("1m")}, "1m0s", "(semanticTimeLimit in .sigils.yaml)"},
		{"invalid", workspace.Config{SemanticTimeLimit: str("soon")}, def.String(), "(the default limit, as semanticTimeLimit in .sigils.yaml is not a duration)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newLimitHarness(t)
				h.s.setPassLimit(tc.cfg)
				h.slow.Store(int64(time.Hour))
				openText(t, h.s, "file:///m.sv", inputDriven)
				<-h.done
				h.msgMu.Lock()
				var shows []string
				for _, m := range h.msgs {
					if strings.HasPrefix(m, "show:") {
						shows = append(shows, m)
					}
				}
				h.msgMu.Unlock()
				if len(shows) != 1 {
					t.Fatalf("%d messages shown, want 1: %q", len(shows), shows)
				}
				for _, want := range []string{"longer than " + tc.limit + " " + tc.from, `"semanticTimeLimit: 2m"`, "or 0 for no limit"} {
					if !strings.Contains(shows[0], want) {
						t.Errorf("%q does not say %q", shows[0], want)
					}
				}
			})
		})
	}
}

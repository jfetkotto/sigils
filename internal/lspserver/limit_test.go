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

	"github.com/jfetkotto/sigils/internal/workspace"
)

// limitHarness is a semantic harness that records every message the client
// is sent and counts the passes, whose hook makes them take slow (a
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
	h.s.sem.SetPassHook(hook)
	t.Cleanup(func() { h.s.sem.SetPassHook(nil) })
	return h
}

// since returns the messages sent from index from on, by kind: "show",
// "giveUpLog" (a log message that a pass was given up), "log" (any other log
// message), "pub".
func (h *limitHarness) since(from int) map[string]int {
	h.msgMu.Lock()
	defer h.msgMu.Unlock()
	out := map[string]int{}
	for _, m := range h.msgs[from:] {
		kind := m[:strings.Index(m, ":")]
		if kind == "log" && strings.Contains(m, "given up") {
			kind = "giveUpLog"
		}
		out[kind]++
	}
	return out
}

// messages returns the text of the messages of kind ("show" or "log") sent.
func (h *limitHarness) messages(kind string) []string {
	h.msgMu.Lock()
	defer h.msgMu.Unlock()
	var out []string
	for _, m := range h.msgs {
		if strings.HasPrefix(m, kind+":") {
			out = append(out, m)
		}
	}
	return out
}

// settle lets fake time run on for long enough for any retry, timer or loop,
// and returns how many passes ended meanwhile.
func (h *limitHarness) settle() int {
	n := 0
	for range 5 {
		time.Sleep(time.Hour)
		synctest.Wait()
		for drained := false; !drained; {
			select {
			case <-h.done:
				n++
			default:
				drained = true
			}
		}
	}
	return n
}

func (h *limitHarness) mark() int {
	h.msgMu.Lock()
	defer h.msgMu.Unlock()
	return len(h.msgs)
}

// A pass that runs past the time limit is given up as an edit would end it:
// nothing is published, the diagnostics already shown stay, the user is told
// once that it is slow and once that it was given up (shown, and logged), and
// no pass runs again until the workspace changes, after which it is checked
// again. A later pass given up is only logged, so a design that always runs
// past the limit does not pop up a message after every edit. Each kind of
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
					h.s.sem.SetPassHook(hook)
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
				if got := h.since(from); got["log"] != 1 || got["show"] != 1 || got["giveUpLog"] != 1 || (kind != "followUp" && got["pub"] != 0) {
					t.Errorf("sent %v, want one notice, one give-up shown and logged, and no diagnostics", got)
				}
				if got := diagnosticCodes(h.diagnostics(uri)); !slices.Equal(got, []string{"assign-to-input"}) {
					t.Errorf("the diagnostics already shown were not kept: %v", got)
				}

				// Given up again after an edit: logged, not shown.
				from = h.mark()
				changeWhole(t, h.s, uri, 3, inputDriven+"// edited again\n")
				if h.settle() == 0 {
					t.Fatal("the edit ran no pass")
				}
				passes = h.passes.Load()
				if h.settle() != 0 || h.passes.Load() != passes {
					t.Error("a pass ran again after the second pass was given up, with no change")
				}
				if got := h.since(from); got["show"] != 0 || got["giveUpLog"] != 1 {
					t.Errorf("the second time sent %v, want the give-up logged once and not shown", got)
				}

				// A change to the workspace checks it again.
				h.s.sem.SetPassHook(nil)
				h.slow.Store(0)
				changeWhole(t, h.s, uri, 4, "module m(input logic a);\nendmodule\n")
				<-h.done
				if got := diagnosticCodes(h.diagnostics(uri)); len(got) != 0 {
					t.Errorf("after the change: %v", got)
				}
			})
		})
	}
}

// The message that a pass was given up, shown and logged, names the limit that
// applied and where it came from, how to raise it or turn it off, and that
// the setting is read when the language server starts.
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
				shows := h.messages("show")
				var logs []string
				for _, m := range h.messages("log") {
					if strings.Contains(m, "given up") {
						logs = append(logs, m)
					}
				}
				if len(shows) != 1 || len(logs) != 1 {
					t.Fatalf("shown %q and logged %q, want one of each", shows, logs)
				}
				for _, m := range []string{shows[0], logs[0]} {
					for _, want := range []string{"longer than " + tc.limit + " " + tc.from, `"semanticTimeLimit: 2m"`, "or 0 for no limit", "restart the language server"} {
						if !strings.Contains(m, want) {
							t.Errorf("%q does not say %q", m, want)
						}
					}
				}
			})
		})
	}
}

// A panic will recur on the same input. Even a full pass already waiting
// after a scoped pass must leave that input alone.
func TestPassPanic(t *testing.T) {
	for _, kind := range []string{"full", "scoped"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const uri = "file:///m.sv"
				h := newLimitHarness(t)
				openText(t, h.s, uri, inputDriven)
				h.wait(t)
				if kind == "scoped" {
					h.s.mu.Lock()
					h.s.semScopedAfter = -1
					h.s.mu.Unlock()
					changeWhole(t, h.s, uri, 2, inputDriven+"// arm full pass\n")
					h.wait(t)
				}
				h.passes.Store(0)
				from := h.mark()
				h.s.sem.SetPassHook(func(full bool) {
					if h.passes.Add(1) == 1 && full != (kind == "full") {
						t.Errorf("unexpected pass for %s: full=%v", kind, full)
					}
					panic("broken pass")
				})
				changeWhole(t, h.s, uri, 3, inputDriven+"// edited\n")
				h.wait(t)
				if !h.s.sem.Abandoned(h.s.index.ASTGeneration()) {
					h.s.sem.SetPassHook(nil)
					h.settle()
					t.Fatal("panic did not abandon the generation")
				}
				h.s.scheduleSemantic()
				h.s.armFullPass()
				h.s.mu.Lock()
				armed := h.s.semFullPending || h.s.semForceFull || h.s.semTimer.Stop()
				h.s.mu.Unlock()
				if armed || h.since(from)["pub"] != 0 {
					t.Error("panic armed another pass or published diagnostics")
				}
				if n := h.settle(); n != 0 || h.passes.Load() != 1 {
					t.Fatalf("%d retries after panic, %d attempts", n, h.passes.Load())
				}
				if got := diagnosticCodes(h.diagnostics(uri)); !slices.Equal(got, []string{"assign-to-input"}) {
					t.Fatalf("lost earlier diagnostics: %v", got)
				}
				h.s.sem.SetCheckAssignments(true)
				h.s.scheduleSemantic()
				if n := h.settle(); n != 1 || h.passes.Load() != 2 {
					t.Fatalf("%d passes after settings change, %d attempts", n, h.passes.Load())
				}
				logs := h.messages("log")
				if len(logs) != 2 || len(h.messages("show")) != 0 {
					t.Fatalf("want one log per panic and no pop-ups, got %v", h.msgs)
				}
				for _, m := range logs {
					if !strings.Contains(m, "panic") || strings.Contains(m, "semanticTimeLimit") {
						t.Errorf("unexpected log: %s", m)
					}
				}
				h.s.sem.SetPassHook(nil)
				changeWhole(t, h.s, uri, 4, "module m; endmodule\n")
				h.wait(t)
				if got := h.diagnostics(uri); len(got) != 0 {
					t.Errorf("after recovery: %v", got)
				}
			})
		})
	}
}

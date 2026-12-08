package semantic

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const busySource = `package p; typedef struct packed { logic [7:0] a; } s_t; localparam int N = 4; endpackage
module m import p::*; (input logic a, output logic b); s_t s; logic [N-1:0] v; int q[$];
  assign b = a; assign v = s.a;
  initial q = q.find(it) with (it > N && it.index < 3);
endmodule`

// Requests are answered while a pass is held up, with the model it is using.
func TestRequestsDoNotWaitForAPass(t *testing.T) {
	const uri = "file:///t.sv"
	s := serviceFor(t, uri, busySource)
	s.checker.cfgMu.Lock() // holds the pass once it has the model
	done := make(chan struct{})
	go func() { s.Diagnostics(); close(done) }()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("the pass was not held")
	default:
	}
	if _, ok := s.Describe(uri, 2, 13, "b"); !ok {
		t.Error("no hover during a pass")
	}
	if _, ok := s.Definition(uri, 2, 13); !ok {
		t.Error("no definition during a pass")
	}
	if len(s.SemanticTokens(uri)) == 0 {
		t.Error("no tokens during a pass")
	}
	if _, ok := s.RenameLocations(uri, 2, 13, "b"); !ok {
		t.Error("no rename during a pass")
	}
	s.checker.cfgMu.Unlock()
	<-done
}

// Passes and requests at once, over generations that keep changing; for -race.
func TestPassesAndRequestsAtOnce(t *testing.T) {
	const uri = "file:///t.sv"
	trees := serviceFor(t, uri, busySource)
	var gen atomic.Uint64
	gen.Store(1)
	s := New(func() Snapshot {
		snap := trees.source()
		snap.Generation = gen.Load()
		return snap
	})
	s.SetGeneration(gen.Load)
	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				f()
			}
		}()
	}
	run(func() { s.Diagnostics() })
	run(func() { s.DiagnosticsFor(map[string]bool{uri: true}) })
	run(func() { s.Describe(uri, 2, 13, "b"); s.Describe(uri, 3, 40, "it") })
	run(func() { s.Definition(uri, 2, 17); s.References(uri, 2, 17, true) })
	run(func() { s.SemanticTokens(uri) })
	run(func() { gen.Add(1); s.Edited() })
	wg.Wait()
}

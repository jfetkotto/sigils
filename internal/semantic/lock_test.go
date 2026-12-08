package semantic

import (
	"sync/atomic"
	"testing"
	"time"
)

// While a diagnostics pass holds the model, a request at the cursor goes
// without it instead of waiting, and has it again afterwards.
func TestQueriesDoNotWaitForABusyModel(t *testing.T) {
	const uri = "file:///t.sv"
	trees := serviceFor(t, uri, "module m(input logic a, output logic b); assign b = a; endmodule")
	var hold atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	s := New(func() Snapshot {
		if hold.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return trees.source()
	})
	const col = 52 // the "a" assigned from
	if _, ok := s.Definition(uri, 0, col); !ok {
		t.Fatal("no definition from an idle model")
	}

	hold.Store(true)
	done := make(chan struct{})
	go func() { s.Diagnostics(); close(done) }()
	<-entered

	start := time.Now()
	if _, ok := s.Describe(uri, 0, col, "a"); ok {
		t.Error("Describe answered from a busy model")
	}
	if _, ok := s.Definition(uri, 0, col); ok {
		t.Error("Definition answered from a busy model")
	}
	if _, ok := s.References(uri, 0, col, true); ok {
		t.Error("References answered from a busy model")
	}
	if _, ok := s.TrySemanticTokens(uri); ok {
		t.Error("TrySemanticTokens answered from a busy model")
	}
	if took := time.Since(start); took > 20*queryPatience {
		t.Errorf("four requests took %v", took)
	}

	// A rename must be complete, so it waits.
	renamed := make(chan bool)
	go func() { _, ok := s.RenameLocations(uri, 0, col, "a"); renamed <- ok }()
	select {
	case <-renamed:
		t.Fatal("RenameLocations did not wait")
	case <-time.After(2 * queryPatience):
	}

	close(release)
	if !<-renamed {
		t.Error("no rename locations after the pass")
	}
	<-done
	if tokens, ok := s.TrySemanticTokens(uri); !ok || len(tokens) == 0 {
		t.Errorf("tokens after the pass: %v, %v", tokens, ok)
	}
}

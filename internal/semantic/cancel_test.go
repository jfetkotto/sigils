package semantic

import (
	"sync/atomic"
	"testing"
)

// A pass over a workspace that has since changed is cancelled and keeps
// nothing; one over the current workspace is not.
func TestEditedCancelsAStalePass(t *testing.T) {
	trees := serviceFor(t, "file:///t.sv", "module m; endmodule")
	var gen atomic.Uint64
	gen.Store(1)
	var edit atomic.Bool
	var s *Service
	s = New(func() Snapshot {
		snap := trees.source()
		snap.Generation = gen.Load()
		return snap
	})
	s.SetGeneration(func() uint64 {
		// The edit arrives as the pass starts.
		if edit.CompareAndSwap(true, false) {
			return gen.Add(1)
		}
		return gen.Load()
	})
	if byFile, g := s.Diagnostics(); byFile == nil || g != 1 {
		t.Fatalf("idle pass: %v, %d", byFile, g)
	}
	s.Edited() // nothing running
	s.SetCheckAssignments(true)
	s = s.checker
	s.fileLocked("")
	ctx, done := s.running(s.gen)
	if ctx.Err() != nil {
		t.Error("a pass over the current workspace was cancelled")
	}
	gen.Add(1)
	s.cancelStale()
	if ctx.Err() == nil {
		t.Error("a stale pass was not cancelled")
	}
	done()
	if byFile, ok := s.computeLocked(settings{}, nil); ok || byFile != nil {
		t.Errorf("a stale pass answered: %v", byFile)
	}
}

// A pass hook sees the passes of the service it was set on only: a test counts
// or holds up passes with it, while servers of earlier tests may still run some.
func TestPassHookIsOneServices(t *testing.T) {
	hooked := serviceFor(t, "file:///t.sv", "module m; endmodule")
	other := serviceFor(t, "file:///t.sv", "module m; endmodule")
	passes := 0
	hooked.SetPassHook(func(bool) { passes++ })
	other.Diagnostics()
	if passes != 0 {
		t.Error("the hook was called by another service's pass")
	}
	hooked.Diagnostics()
	if passes != 1 {
		t.Errorf("the hook was called %d times by its own service's pass, want 1", passes)
	}
}

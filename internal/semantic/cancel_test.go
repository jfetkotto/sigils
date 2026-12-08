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

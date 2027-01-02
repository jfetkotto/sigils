package semantic

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jfetkotto/svparse/v2/diag"
	"github.com/jfetkotto/svparse/v2/elab"
	"github.com/jfetkotto/svparse/v2/lint"
	"github.com/jfetkotto/svparse/v2/sema"
)

// slowDesign has one finding of each kind a pass makes once elaboration has
// begun: unknown-module comes from elaboration, unused-signal from lint.
const slowDesign = "module leaf(input a, output b);\n  logic spare;\n  assign b = a;\nendmodule\nmodule top(input a, output b);\n  leaf l(a, b);\n  missing u();\nendmodule\n"

func codesOf(ds []diag.Diagnostic) map[string]bool {
	out := map[string]bool{}
	for _, d := range ds {
		out[d.Code] = true
	}
	return out
}

// However long elaboration takes, a pass reports what it would have reported
// had it been quick: only an edit, or a limit (none is set here), ends it
// early. The clock is synctest's, so the minute costs nothing.
func TestSlowElaborationLosesNoFindings(t *testing.T) {
	const uri = "file:///t.sv"
	for _, tc := range []struct {
		name string
		run  func(*Service) map[string][]diag.Diagnostic
	}{
		{"full", func(s *Service) map[string][]diag.Diagnostic {
			byFile, _ := s.Diagnostics()
			return byFile
		}},
		{"scoped", func(s *Service) map[string][]diag.Diagnostic {
			byFile, _ := s.DiagnosticsFor(map[string]bool{uri: true})
			return byFile
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := serviceFor(t, uri, slowDesign)
				s.SetLint(&lint.Config{})
				s.checker.elaborate = func(ctx context.Context, c *sema.Compilation, o elab.Options) (*elab.Design, []diag.Diagnostic) {
					time.Sleep(time.Minute)
					return elab.Elaborate(ctx, c, o)
				}
				got := codesOf(tc.run(s)[uri])
				for _, want := range []string{"unknown-module", "unused-signal"} {
					if !got[want] {
						t.Errorf("%s is missing from %v", want, got)
					}
				}
			})
		})
	}
}

// An edit while elaboration runs ends the pass with nothing kept, and the pass
// over the edited workspace is complete.
func TestEditDuringElaborationKeepsNothing(t *testing.T) {
	const uri = "file:///t.sv"
	trees := serviceFor(t, uri, slowDesign)
	gen := uint64(1)
	s := New(func() Snapshot {
		snap := trees.source()
		snap.Generation = gen
		return snap
	})
	s.SetGeneration(func() uint64 { return gen })
	s.SetLint(&lint.Config{})
	edit := true
	s.checker.elaborate = func(ctx context.Context, c *sema.Compilation, o elab.Options) (*elab.Design, []diag.Diagnostic) {
		if edit {
			edit = false
			gen++
			s.Edited()
		}
		return elab.Elaborate(ctx, c, o)
	}
	if byFile, g := s.Diagnostics(); byFile != nil || g != 0 {
		t.Fatalf("a pass an edit interrupted answered: %v, %d", byFile, g)
	}
	if s.checker.design != nil || s.checker.diagsOK {
		t.Fatal("a pass an edit interrupted kept its design or its diagnostics")
	}
	byFile, g := s.Diagnostics()
	if got := codesOf(byFile[uri]); g != 2 || !got["unknown-module"] || !got["unused-signal"] {
		t.Fatalf("the pass after the edit: %v, %d", got, g)
	}
}

// limitedService is a Service over slowDesign whose elaboration takes long,
// ending early only when its context does, as elab.Elaborate does, with the
// limits of PassLimits and a count of the slow notices and elaborations.
type limitedService struct {
	*Service
	gen        atomic.Uint64
	took       time.Duration
	notices    atomic.Int32
	elaborated atomic.Int32
}

func newLimitedService(t *testing.T, took time.Duration) *limitedService {
	const uri = "file:///t.sv"
	trees := serviceFor(t, uri, slowDesign)
	l := &limitedService{took: took}
	l.gen.Store(1)
	l.Service = New(func() Snapshot {
		snap := trees.source()
		snap.Generation = l.gen.Load()
		return snap
	})
	l.SetGeneration(l.gen.Load)
	l.SetLint(&lint.Config{})
	l.checker.elaborate = func(ctx context.Context, c *sema.Compilation, o elab.Options) (*elab.Design, []diag.Diagnostic) {
		l.elaborated.Add(1)
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(l.took):
		}
		return elab.Elaborate(ctx, c, o)
	}
	l.SetPassLimits(PassLimits{Notice: 10 * time.Second, Slow: func(time.Duration) { l.notices.Add(1) }, Abandon: 30 * time.Second})
	return l
}

// A pass that runs past the limit is given up as an edit would end it: it
// answers nothing and keeps no design or diagnostics, and the user is told
// once that it is slow. Asked again over the same workspace it returns at
// once, without elaborating again. The clock is synctest's.
func TestPassPastTheLimitIsGivenUp(t *testing.T) {
	const uri = "file:///t.sv"
	for _, tc := range []struct {
		name string
		run  func(*Service) (map[string][]diag.Diagnostic, uint64)
	}{
		{"full", func(s *Service) (map[string][]diag.Diagnostic, uint64) { return s.Diagnostics() }},
		{"scoped", func(s *Service) (map[string][]diag.Diagnostic, uint64) {
			return s.DiagnosticsFor(map[string]bool{uri: true})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newLimitedService(t, time.Hour)
				start := time.Now()
				if byFile, g := tc.run(s.Service); byFile != nil || g != 0 {
					t.Fatalf("a pass past the limit answered: %v, %d", byFile, g)
				}
				if took := time.Since(start); took != 30*time.Second {
					t.Errorf("the pass was given up after %v, want 30s", took)
				}
				if s.checker.design != nil || s.checker.diagsOK {
					t.Error("a pass given up kept its design or its diagnostics")
				}
				if n := s.notices.Load(); n != 1 {
					t.Errorf("%d notices that the pass is slow, want 1", n)
				}
				if !s.Abandoned(1) || s.Abandoned(2) {
					t.Errorf("Abandoned(1) %v, Abandoned(2) %v; want true, false", s.Abandoned(1), s.Abandoned(2))
				}
				start = time.Now()
				for range 3 {
					if byFile, g := tc.run(s.Service); byFile != nil || g != 0 {
						t.Fatalf("asked again, a pass given up answered: %v, %d", byFile, g)
					}
				}
				if s.Diagnostics(); time.Since(start) != 0 || s.elaborated.Load() != 1 || s.notices.Load() != 1 {
					t.Errorf("asked again, the pass ran again: %v, %d elaborations, %d notices", time.Since(start), s.elaborated.Load(), s.notices.Load())
				}
			})
		})
	}
}

// A pass that finishes inside the limit answers as before, with one notice if
// it ran past the notice delay and none if it did not.
func TestPassInsideTheLimitIsUnchanged(t *testing.T) {
	const uri = "file:///t.sv"
	for _, tc := range []struct {
		took    time.Duration
		notices int32
	}{{20 * time.Second, 1}, {time.Second, 0}} {
		synctest.Test(t, func(t *testing.T) {
			s := newLimitedService(t, tc.took)
			byFile, g := s.Diagnostics()
			if got := codesOf(byFile[uri]); g != 1 || !got["unknown-module"] || !got["unused-signal"] {
				t.Errorf("took %v: %v, %d", tc.took, got, g)
			}
			if s.Abandoned(1) {
				t.Errorf("took %v: given up", tc.took)
			}
			if n := s.notices.Load(); n != tc.notices {
				t.Errorf("took %v: %d notices, want %d", tc.took, n, tc.notices)
			}
		})
	}
}

// A pass given up runs again once the workspace, the settings or the limits
// change, and not before.
func TestPassGivenUpRunsAgainAfterAChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*limitedService)
	}{
		{"edit", func(s *limitedService) { s.gen.Add(1); s.Edited() }},
		{"settings", func(s *limitedService) { s.SetLint(&lint.Config{}) }},
		{"limits", func(s *limitedService) { s.SetPassLimits(PassLimits{Abandon: time.Hour}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newLimitedService(t, 10*time.Minute)
				if byFile, _ := s.Diagnostics(); byFile != nil || !s.Abandoned(s.gen.Load()) {
					t.Fatal("the pass was not given up")
				}
				tc.change(s)
				if s.Abandoned(s.gen.Load()) {
					t.Error("still given up after the change")
				}
				s.took = time.Second
				byFile, _ := s.Diagnostics()
				if got := codesOf(byFile["file:///t.sv"]); !got["unknown-module"] || s.elaborated.Load() != 2 {
					t.Errorf("after the change: %v, %d elaborations", got, s.elaborated.Load())
				}
			})
		})
	}
}

// Building the view can panic before the checker has adopted its generation.
func TestPanicPreparingView(t *testing.T) {
	var gen uint64 = 1
	attempts := 0
	s := New(func() Snapshot {
		attempts++
		if gen == 1 {
			panic("broken snapshot")
		}
		return Snapshot{Generation: gen}
	})
	s.SetGeneration(func() uint64 { return gen })
	s.Diagnostics()
	s.DiagnosticsFor(map[string]bool{"f": true})
	if !s.Abandoned(gen) || attempts != 1 {
		t.Fatalf("abandoned %v after %d attempts", s.Abandoned(gen), attempts)
	}
	gen++
	if ds, got := s.Diagnostics(); ds == nil || got != gen {
		t.Fatal("no recovery after edit")
	}
}

// A panic must be attributed to the inputs the checker saw. Recording
// whichever settings or generation happen to be current would block recovery.
func TestPassPanicDuringChange(t *testing.T) {
	for _, change := range []string{"edit", "settings", "limits"} {
		t.Run(change, func(t *testing.T) {
			gen := uint64(1)
			s := New(func() Snapshot { return Snapshot{Generation: gen} })
			s.SetGeneration(func() uint64 { return gen })
			attempts := 0
			s.SetPassHook(func(bool) {
				attempts++
				if attempts > 1 {
					panic("new inputs")
				}
				switch change {
				case "edit":
					gen++
					s.Edited()
				case "settings":
					s.SetCheckAssignments(true)
				case "limits":
					s.SetPassLimits(PassLimits{})
				}
				panic("stale pass")
			})
			s.Diagnostics()
			if s.Abandoned(gen) {
				t.Error("the new inputs were abandoned")
			}
			s.Diagnostics()
			s.Diagnostics()
			if attempts != 2 || !s.Abandoned(gen) {
				t.Errorf("want one attempt on each input, got %d attempts", attempts)
			}
		})
	}
}

// A scoped pass may pay for elaboration. The full pass must count it
// exactly once, without counting the scoped checks. All delays are virtual.
func TestFullPassCostIncludesElaboration(t *testing.T) {
	const uri = "file:///t.sv"
	for _, scoped := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			s := serviceFor(t, uri, slowDesign)
			s.checker.elaborate = func(ctx context.Context, c *sema.Compilation, o elab.Options) (*elab.Design, []diag.Diagnostic) {
				time.Sleep(250 * time.Millisecond)
				return elab.Elaborate(ctx, c, o)
			}
			s.SetPassHook(func(full bool) {
				if full {
					time.Sleep(100 * time.Millisecond)
				} else {
					time.Sleep(50 * time.Millisecond)
				}
			})
			if scoped {
				s.DiagnosticsFor(map[string]bool{uri: true})
			}
			for i := range 2 {
				_, gen, cost := s.DiagnosticsWithCost()
				if gen != 1 || cost != 350*time.Millisecond {
					t.Errorf("scoped first %v, call %d: generation %d, cost %v, want 1 and 350ms", scoped, i+1, gen, cost)
				}
			}
		})
	}
}

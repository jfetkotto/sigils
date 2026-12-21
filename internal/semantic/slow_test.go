package semantic

import (
	"context"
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
// had it been quick: only an edit ends it early. The clock is synctest's, so
// the minute costs nothing.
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

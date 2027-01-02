package lspserver

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfetkotto/sigils/internal/workspace"
)

type failingDiscoverer struct {
	fakeDiscoverer
	failRoots bool
	failFiles atomic.Bool
	failed    chan struct{}
}

func (d *failingDiscoverer) Roots(ctx context.Context) ([]workspace.Root, error) {
	if d.failRoots {
		return nil, errors.New("cannot list roots")
	}
	return d.fakeDiscoverer.Roots(ctx)
}

func (d *failingDiscoverer) Files(ctx context.Context, root workspace.Root) ([]workspace.SourceFile, error) {
	if d.failFiles.Load() {
		if d.failed != nil {
			close(d.failed)
			d.failed = nil
		}
		return nil, errors.New("cannot list files")
	}
	return d.fakeDiscoverer.Files(ctx, root)
}

func TestFailedDiscoveryKeepsClosedFiles(t *testing.T) {
	for _, fail := range []string{"roots", "files", "cancelled"} {
		t.Run(fail, func(t *testing.T) {
			s := newTestServer()
			path := filepath.Join(t.TempDir(), "leaf.sv")
			writeFileT(t, path, "module leaf; endmodule\n")
			d := &failingDiscoverer{}
			d.files = []workspace.SourceFile{{LogicalPath: path, ResolvedPath: evalSymT(t, path)}}
			_, prev := s.rebuildIndex(t.Context(), d, nil)
			gen := s.index.ASTGeneration()
			d.files = nil
			d.failRoots = fail == "roots"
			d.failFiles.Store(fail == "files")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if fail == "cancelled" {
				cancel()
			}
			_, prev = s.rebuildIndex(ctx, d, prev)
			if _, ok := s.index.Lookup("leaf"); !ok || !prev[pathToURI(path)] || gen != s.index.ASTGeneration() {
				t.Fatal("failed discovery changed the index or lost the closed file")
			}

			// An empty list that was read successfully really does remove leaf.
			d.failRoots = false
			d.failFiles.Store(false)
			s.rebuildIndex(t.Context(), d, prev)
			if _, ok := s.index.Lookup("leaf"); ok {
				t.Error("leaf still indexed after successful empty discovery")
			}
		})
	}
}

// The filelist need not change again once discovery recovers. Until it
// does, edits to a previously listed file must still reach the index.
func TestFailedDiscoveryKeepsWatchingAndRetries(t *testing.T) {
	dir := evalSymT(t, t.TempDir())
	path, list := filepath.Join(dir, "leaf.sv"), filepath.Join(dir, "files.f")
	writeFileT(t, path, "module leaf; endmodule\n")
	writeFileT(t, list, "leaf.sv\n")
	failed := make(chan struct{})
	d := &failingDiscoverer{failed: failed}
	d.files = []workspace.SourceFile{{LogicalPath: path, ResolvedPath: path}}
	d.visitedFilelists = []string{list}
	s := newTestServer()
	s.watchDebounce = 10 * time.Millisecond
	armed := make(chan struct{}, 1)
	s.watchArmed = func() {
		select {
		case armed <- struct{}{}:
		default:
		}
	}
	startReading(t, s, d)
	waitArmed(t, armed)
	d.failFiles.Store(true)
	writeFileT(t, list, "")
	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("filelist edit did not trigger discovery")
	}
	writeFileT(t, path, "module changed; endmodule\n")
	waitForModule(t, s, "changed", true)
	d.files = nil
	d.failFiles.Store(false)
	waitForModule(t, s, "changed", false)
}

func TestFailedInitialDiscoveryHoldsDiagnosticsUntilRecovery(t *testing.T) {
	s := newTestServer()
	s.watchDebounce = 10 * time.Millisecond
	armed := make(chan struct{}, 2)
	s.watchArmed = func() { armed <- struct{}{} }
	path := filepath.Join(t.TempDir(), "leaf.sv")
	writeFileT(t, path, "module leaf; endmodule\n")
	d := &failingDiscoverer{}
	d.files = []workspace.SourceFile{{LogicalPath: path, ResolvedPath: evalSymT(t, path)}}
	d.pendingDefines = map[string]string{"READY": "1"}
	d.failFiles.Store(true)
	startReading(t, s, d)
	waitArmed(t, armed)
	// No filelist names this buffer, so only the first reading's syntax
	// hold remembers to rescan it once the defines are available.
	uri := pathToURI(filepath.Join(t.TempDir(), "loose.sv"))
	openText(t, s, uri, "`ifdef READY\nmodule ready; endmodule\n`else\nmodule stale; endmodule\n`endif\n")
	if s.indexingCount() != 1 || !s.holdSyntaxOf(uri) {
		t.Error("diagnostics released before initial discovery succeeded")
	}
	d.failFiles.Store(false)
	waitArmed(t, armed)
	if _, ok := s.index.Lookup("ready"); !ok {
		t.Errorf("after recovery, loose.sv declares %v", declared(s, uri))
	}
	if _, ok := s.index.Lookup("leaf"); !ok {
		t.Error("listed file missing after recovery")
	}
	if s.indexingCount() != 0 || s.holdSyntaxOf(uri) {
		t.Error("diagnostics still held after recovery")
	}
}

func TestFailedInitialDiscoveryReleasesHoldsOnCancellation(t *testing.T) {
	s := newTestServer()
	armed := make(chan struct{}, 1)
	s.watchArmed = func() { armed <- struct{}{} }
	d := &failingDiscoverer{failRoots: true}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := s.indexAndWatch(ctx, d)
	waitArmed(t, armed)
	cancel()
	<-done
	if s.indexingCount() != 0 || s.holdSyntaxOf("file:///loose.sv") {
		t.Error("diagnostics still held after cancellation")
	}
}

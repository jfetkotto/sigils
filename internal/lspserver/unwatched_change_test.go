package lspserver

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jfetkotto/sigils/internal/sv"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// unwatchedDiscoverer is a filelist workspace that calls beforeWatch once,
// after the first reading of the workspace has ended and before its files are
// watched: indexAndWatch asks for the filelists to watch between the two.
type unwatchedDiscoverer struct {
	*workspace.FilelistDiscoverer
	beforeWatch func()
	once        sync.Once
}

func (d *unwatchedDiscoverer) VisitedFilelists() []string {
	d.once.Do(d.beforeWatch)
	return d.FilelistDiscoverer.VisitedFilelists()
}

// unwatchedWorkspace writes a workspace whose top.sv includes defs.svh and
// returns a server for it, its directory and its discoverer.
func unwatchedWorkspace(t *testing.T) (*Server, string, *unwatchedDiscoverer) {
	t.Helper()
	dir := evalSymT(t, t.TempDir())
	writeFileT(t, filepath.Join(dir, "top.f"), "top.sv\nleaf.sv\n")
	writeFileT(t, filepath.Join(dir, "top.sv"), "`include \"defs.svh\"\nmodule top;\nendmodule\n`ifdef OLD\nmodule from_old;\nendmodule\n`else\nmodule from_new;\nendmodule\n`endif\n")
	writeFileT(t, filepath.Join(dir, "defs.svh"), "`define OLD\n")
	writeFileT(t, filepath.Join(dir, "leaf.sv"), "module leaf;\nendmodule\n")
	writeFileT(t, filepath.Join(dir, "extra.sv"), "module extra;\nendmodule\n")
	s := newTestServer()
	s.watchDebounce = time.Millisecond
	d := &unwatchedDiscoverer{
		FilelistDiscoverer: workspace.NewFilelistDiscoverer(workspace.Root{Path: dir}, workspace.Config{Filelists: []string{"top.f"}}, func(msg string) { t.Log(msg) }),
		beforeWatch:        func() {},
	}
	return s, dir, d
}

func waitForModule(t *testing.T, s *Server, name string, want bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := s.index.Lookup(name); ok == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("module %s: indexed = %v, want %v", name, !want, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A file that changes after it was read and before it is watched produces no
// event, and nothing would read it again until its next change: the index has
// to catch up with it when the watching starts.
func TestChangeBeforeWatchingIsReindexed(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, dir string)
		module string
		want   bool
	}{
		{"source file", func(t *testing.T, dir string) {
			writeFileT(t, filepath.Join(dir, "leaf.sv"), "module renamed;\nendmodule\n")
		}, "renamed", true},
		{"removed source file", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "leaf.sv")); err != nil {
				t.Fatal(err)
			}
		}, "leaf", false},
		{"included header", func(t *testing.T, dir string) {
			writeFileT(t, filepath.Join(dir, "defs.svh"), "\n")
		}, "from_new", true},
		{"filelist", func(t *testing.T, dir string) {
			writeFileT(t, filepath.Join(dir, "top.f"), "top.sv\nleaf.sv\nextra.sv\n")
		}, "extra", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, dir, d := unwatchedWorkspace(t)
			changed := make(chan struct{})
			d.beforeWatch = func() { c.change(t, dir); close(changed) }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s.indexAndWatch(ctx, d)
			<-changed // the reading has ended, so what it indexed is there to be corrected
			waitForModule(t, s, c.module, c.want)
		})
	}
}

// A header is read by each file that includes it and then for itself. When it
// changes in between, its own entry is up to date but its includers' are not,
// so it is the first of those reads that counts.
func TestHeaderChangedDuringReadingRescansItsIncluder(t *testing.T) {
	s, dir, d := unwatchedWorkspace(t)
	topURI := pathToURI(filepath.Join(dir, "top.sv"))
	var once sync.Once
	hook := func(uri string) {
		if uri == topURI {
			once.Do(func() { writeFileT(t, filepath.Join(dir, "defs.svh"), "\n") })
		}
	}
	sv.AfterScanHook.Store(&hook)
	t.Cleanup(func() { sv.AfterScanHook.Store(nil) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.indexAndWatch(ctx, d)
	waitForModule(t, s, "from_new", true)
}

// A workspace that did not change while it was read is not read or scanned
// again: that would cost a large one a second reading at every start, and
// discard the semantic pass over the first.
func TestUnchangedWorkspaceHasNothingMissed(t *testing.T) {
	s, _, d := unwatchedWorkspace(t)
	ctx := context.Background()
	found := s.discover(ctx, d)
	files, _ := s.applyRebuild(ctx, d, found, nil)
	if len(files) != 3 { // top.sv, leaf.sv and the header top.sv includes
		t.Fatalf("read %v, want 3 files", files)
	}
	if changed, filelist := s.changedSinceRead(ctx, d, found.stamps, files); len(changed) > 0 || filelist {
		t.Errorf("reported %v changed, filelist changed = %t", changed, filelist)
	}
}

package lspserver

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jfetkotto/sigils/internal/sv"
	"github.com/jfetkotto/sigils/internal/workspace"
)

// randomWorkspace changes the files of a small workspace at random. Its files
// are filelists (one nested), listed sources and headers (one in an include
// directory, one reached only through another). With odd set, top.f also names
// files by paths that lead nowhere, though they would if ".." were taken out of
// them, and one through a link that dangles while its target is missing. With
// conditional set, files include and define under an `ifdef, so what one
// includes can depend on another, and a header that may only be reached that way
// is alone in its directory.
type randomWorkspace struct {
	t                *testing.T
	dir              string
	files            []string
	odd, conditional bool

	mu   sync.Mutex
	rng  *rand.Rand
	n    int // writes so far; each text is longer than the last, so no two of a file match by size
	left int // changes still to make at the hooks
	log  []string
}

var randomFiles = []string{"top.f", "nested.f", "a.sv", "b.sv", "c.sv", "d.sv", "h1.svh", "inc/h2.svh", "h3.svh"}

// The file that top.f names as links/e.sv.
const linkedFile = "target/e.sv"

// The header that is only included under an `ifdef.
const conditionalHeader = "other/h4.svh"

// text makes up the contents of name. The sources and headers define and test
// each other's macros, so an out-of-date scan of any one shows in others.
func (w *randomWorkspace) text(name string) string {
	w.n++
	pick := func(p float64, line string) string {
		if w.rng.Float64() < p {
			return line + "\n"
		}
		return ""
	}
	macro := func() string { return string(rune('P' + w.rng.IntN(3))) }
	pad := strings.Repeat("x", w.n)
	stem := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	switch {
	case name == "top.f":
		odd := ""
		if w.odd {
			odd = pick(.5, w.dir+"/none/../b.sv") + pick(.5, w.dir+"/link/../c.sv") + pick(.5, "-f "+w.dir+"/none/../nested.f") + pick(.8, "links/e.sv")
		}
		if w.conditional {
			odd += "+incdir+other\n"
		}
		return "+incdir+inc\n" + odd + pick(.8, "a.sv") + pick(.8, "b.sv") + pick(.8, "nested.f") + pick(.8, "c.sv") + "# " + pad + "\n"
	case name == "nested.f":
		return pick(.3, "+define+Q") + pick(.8, "d.sv") + "# " + pad + "\n"
	}
	m := macro()
	out := ""
	if name != "h3.svh" {
		out += pick(.5, "`include \"h3.svh\"")
	}
	if filepath.Ext(name) == ".sv" {
		out += pick(.6, "`include \"h1.svh\"") + pick(.6, "`include \"h2.svh\"")
	}
	if w.conditional && name != conditionalHeader {
		out += pick(.6, "`ifdef "+macro()+"\n`include \"h4.svh\"\n`endif") + pick(.4, "`ifdef "+macro()+"\n`define "+macro()+"\n`endif")
	}
	out += pick(.5, "`define "+macro()) + pick(.2, "`undef "+macro())
	return out + fmt.Sprintf("`ifdef %s\nmodule %s_with_%s;\nendmodule\n`else\nmodule %s_%d;\nendmodule\n`endif\n// %s\n", m, stem, m, stem, w.n, pad)
}

// badDescriptor reports whether err is what a test's own file access gets when
// fsnotify closes its descriptor. On macOS v1.10.1 can close one twice when a
// watcher is closed as a file it watches is deleted, and by the second time the
// number may be this file's, and then a directory's in its place. It says
// nothing about the server, so the access is made again.
func badDescriptor(err error) bool {
	return errors.Is(err, syscall.EBADF) || errors.Is(err, syscall.EISDIR)
}

// read returns the text of name, or "" if it is not there.
func (w *randomWorkspace) read(name string) string {
	path := filepath.Join(w.dir, name)
	text, err := os.ReadFile(path)
	for badDescriptor(err) {
		text, err = os.ReadFile(path)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.t.Error(err)
	}
	return string(text)
}

// write gives name a new text.
func (w *randomWorkspace) write(name string) {
	text := []byte(w.text(name))
	path := filepath.Join(w.dir, name)
	err := os.WriteFile(path, text, 0o644)
	for badDescriptor(err) {
		err = os.WriteFile(path, text, 0o644)
	}
	if err != nil {
		w.t.Error(err)
	}
}

// change makes one random change, if it may still make any, with odds p.
func (w *randomWorkspace) change(where string, p float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.left == 0 || w.rng.Float64() >= p {
		return
	}
	w.left--
	name := w.files[w.rng.IntN(len(w.files))]
	path := filepath.Join(w.dir, name)
	op := "rewrite"
	_, err := os.Stat(path)
	_, awayErr := os.Stat(path + ".away")
	switch {
	case err == nil && w.rng.IntN(3) == 0:
		op = "delete"
		removeT(w.t, path)
	case err == nil && w.rng.IntN(2) == 0:
		op = "move away"
		renameT(w.t, path, path+".away")
	case err != nil && awayErr == nil && w.rng.IntN(3) > 0:
		op = "move back"
		renameT(w.t, path+".away", path)
	default:
		w.write(name)
	}
	w.log = append(w.log, fmt.Sprintf("%s: %s %s", where, op, name))
}

// stop allows no more changes and puts back any filelist that is missing: the
// files of one that stays missing are kept, which a fresh server cannot do.
func (w *randomWorkspace) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.left = 0
	for _, name := range []string{"nested.f", "top.f"} {
		if _, err := os.Stat(filepath.Join(w.dir, name)); err != nil {
			w.write(name)
			w.log = append(w.log, "end: restore "+name)
		}
	}
}

// indexed describes what the index of s holds for the workspace's files, and
// what is wrong with it whatever a fresh server holds. Three things may differ
// from a fresh server's, as they may after any edit, and are left out:
//
//   - A header's declarations are those of the last scan to reach it, its own
//     or an includer's, which has other macros: they are only checked to be in
//     the header's text as it is. Its errors are too, but they can only differ
//     in the conditional mode, where they are left out.
//   - A header that no source includes any more stays until the next reading.
//   - What a header's own scan includes under an `ifdef goes by the macros its
//     first includer left when it was scanned, and it is not scanned again when
//     those change.
func (w *randomWorkspace) indexed(s *Server) string {
	var b strings.Builder
	trees := map[string]bool{}
	for _, f := range s.index.Snapshot().Files {
		trees[f.Path] = true
	}
	names := slices.Clone(randomFiles)
	if w.odd {
		names = append(names, "links/e.sv") // the index has it by the name it is listed under
	}
	if w.conditional {
		names = append(names, conditionalHeader)
	}
	reached := map[string]bool{}
	for _, name := range names {
		if filepath.Ext(name) == ".sv" {
			for _, inc := range s.index.IncludesOf(pathToURI(filepath.Join(w.dir, name))) {
				reached[inc] = true
			}
		}
	}
	misses := s.index.Misses()
	for _, name := range names {
		path := filepath.Join(w.dir, name)
		uri := pathToURI(path)
		header := filepath.Ext(name) == ".svh"
		if header && !reached[uri] {
			continue
		}
		fmt.Fprintf(&b, "%s: scanned %t", name, trees[uri])
		if !header || !w.conditional {
			includes := s.index.IncludesOf(uri)
			slices.Sort(includes)
			b.WriteString(", includes")
			for _, inc := range includes {
				fmt.Fprintf(&b, " %s", filepath.Base(inc))
			}
			fmt.Fprintf(&b, ", misses %d", len(misses[uri]))
		}
		text := w.read(name)
		for _, d := range s.index.FileDeclarations(uri) {
			if !header {
				fmt.Fprintf(&b, ", declares %s", d.Name)
			} else if !strings.Contains(text, "module "+d.Name+";") {
				fmt.Fprintf(&b, ", declares %s, which is not in it", d.Name)
			}
		}
		for _, d := range s.index.Diagnostics(uri) {
			if header && w.conditional {
				break
			}
			fmt.Fprintf(&b, ", error at %d: %s", d.Line, d.Message)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// texts is the workspace's files as they are, for a failure's message.
func (w *randomWorkspace) texts() string {
	var b strings.Builder
	for _, name := range w.files {
		if text := w.read(name); text != "" {
			fmt.Fprintf(&b, "=== %s\n%s", name, text)
		}
	}
	return b.String()
}

// everyWatchDiscoverer calls discovered after each discovery and beforeWatch
// before each watch.
type everyWatchDiscoverer struct {
	*workspace.FilelistDiscoverer
	discovered, beforeWatch func()
}

func (d *everyWatchDiscoverer) Files(ctx context.Context, root workspace.Root) ([]workspace.SourceFile, error) {
	files, err := d.FilelistDiscoverer.Files(ctx, root)
	d.discovered()
	return files, err
}

func (d *everyWatchDiscoverer) VisitedFilelists() []string {
	d.beforeWatch()
	return d.FilelistDiscoverer.VisitedFilelists()
}

// Whatever is deleted, rewritten, or moved away and back while the workspace
// is read, and wherever in the reading, the index ends as a fresh server's
// would. The changes come at fixed points (after discovery, after a scan and
// before it is written, before and after the watch starts), from a seed for
// each sequence. SIGILS_SEQUENCES asks for more sequences than CI runs, and
// SIGILS_FIRST_SEQUENCE for one that failed to be run again.
func TestRandomChangesDuringReading(t *testing.T) { testRandomChanges(t, false, false) }

// The same with odd paths in the filelist.
func TestRandomChangesWithOddPaths(t *testing.T) { testRandomChanges(t, true, false) }

// The same with includes and defines that depend on macros.
func TestRandomChangesWithConditionals(t *testing.T) { testRandomChanges(t, false, true) }

func testRandomChanges(t *testing.T, odd, conditional bool) {
	sequences := 100
	if n, err := strconv.Atoi(os.Getenv("SIGILS_SEQUENCES")); err == nil {
		sequences = n
	}
	oneWorker(t)
	t.Cleanup(func() { sv.AfterScanHook.Store(nil) })
	first, _ := strconv.Atoi(os.Getenv("SIGILS_FIRST_SEQUENCE"))
	for seed := first; seed < first+sequences; seed++ {
		w := &randomWorkspace{t: t, dir: evalSymT(t, t.TempDir()), files: randomFiles, odd: odd, conditional: conditional, rng: rand.New(rand.NewPCG(81, uint64(seed)))}
		mkdirT(t, filepath.Join(w.dir, "inc"))
		if odd {
			w.files = append(slices.Clone(randomFiles), linkedFile)
			for _, dir := range []string{"target", "links", "elsewhere/deep"} {
				mkdirT(t, filepath.Join(w.dir, dir))
			}
			symlinkT(t, filepath.Join("..", linkedFile), filepath.Join(w.dir, "links", "e.sv"))
			symlinkT(t, filepath.Join("elsewhere", "deep"), filepath.Join(w.dir, "link"))
		}
		if conditional {
			w.files = append(slices.Clone(randomFiles), conditionalHeader)
			mkdirT(t, filepath.Join(w.dir, "other"))
		}
		for _, name := range w.files {
			if w.rng.IntN(8) > 0 {
				w.write(name)
			} else {
				w.log = append(w.log, "start: without "+name)
			}
		}
		w.left = 1 + w.rng.IntN(10)

		hook := func(uri string) { w.change("scan of "+filepath.Base(uri), .4) }
		sv.AfterScanHook.Store(&hook)
		cfg := workspace.Config{Filelists: []string{"top.f"}}
		d := &everyWatchDiscoverer{
			FilelistDiscoverer: workspace.NewFilelistDiscoverer(workspace.Root{Path: w.dir}, cfg, nil),
			discovered:         func() { w.change("discovered", .4) },
			beforeWatch:        func() { w.change("before the watch", .6) },
		}
		s := newTestServer()
		s.watchDebounce, s.macroDebounce = time.Millisecond, time.Millisecond
		armed := make(chan struct{}, 1)
		s.watchArmed = func() {
			w.change("watching", .4)
			select {
			case armed <- struct{}{}:
			default:
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		ended := s.indexAndWatch(ctx, d)
		<-armed
		w.stop()

		// fresh is what a new server holds. A file it could not read (see
		// badDescriptor) would be missing from that, and nothing watches for it,
		// so it is asked for again while the two differ.
		fresh := func() string {
			fresh := newTestServer()
			d := workspace.NewFilelistDiscoverer(workspace.Root{Path: w.dir}, cfg, nil)
			fresh.rebuildIndex(ctx, d, nil)
			if d.FilelistsChanged() {
				t.Errorf("sequence %d: a filelist looks changed though nothing has touched it since\n%s\nfiles:\n%s", seed, strings.Join(w.log, "\n"), w.texts())
			}
			return w.indexed(fresh)
		}
		want := fresh()
		deadline := time.Now().Add(10 * time.Second)
		for i := 1; ; i++ {
			got := w.indexed(s)
			if got == want {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("sequence %d:\n%s\nindex:\n%s\na fresh server's:\n%s\nfiles:\n%s", seed, strings.Join(w.log, "\n"), got, want, w.texts())
				break
			}
			time.Sleep(time.Millisecond)
			if i%500 == 0 {
				want = fresh()
			}
		}
		cancel()
		<-ended
	}
}

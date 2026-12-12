package sv

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// randomFile is a file that defines, undefines, tests and uses a few macros.
func randomFile(r *rand.Rand, n int) string {
	var b strings.Builder
	name := func() string { return fmt.Sprintf("M%d", r.IntN(4)) }
	for range 1 + r.IntN(4) {
		switch r.IntN(9) {
		case 0:
			fmt.Fprintf(&b, "`define %s v%d\n", name(), r.IntN(3))
		case 1:
			fmt.Fprintf(&b, "`undef %s\n", name())
		case 2:
			fmt.Fprintf(&b, "`ifdef %s\n`define %s w%d\n`else\n`undef %s\n`endif\n", name(), name(), r.IntN(3), name())
		case 3:
			fmt.Fprintf(&b, "`define %s `%s\n", name(), name())
		case 4:
			m := name()
			fmt.Fprintf(&b, "`ifdef %s\nmodule has%d_%s; endmodule\n`endif\n", m, n, m)
		case 5:
			m := name()
			fmt.Fprintf(&b, "`ifdef %s\nmodule use%d_%s; logic `%s; endmodule\n`endif\n", m, n, m, m)
		case 6:
			if r.IntN(4) == 0 {
				b.WriteString("`undefineall\n")
			}
		case 7:
			b.WriteString("`include \"h.svh\"\n")
		default:
			fmt.Fprintf(&b, "module plain%d_%d; endmodule\n", n, r.IntN(9))
		}
	}
	return b.String()
}

// Bringing the later files up to date after edits gives what indexing the same
// texts afresh would.
func TestUnitIncrementalMatchesFresh(t *testing.T) {
	const header = "`ifndef H_SVH\n`define H_SVH\n`define M0 from_h\nmodule in_h; endmodule\n`endif\n"
	order := []string{"f0.sv", "f1.sv", "f2.sv", "h.svh", "f3.sv", "f4.sv", "f5.sv"}
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 7))
		files := map[string]string{"file:///h.svh": header}
		for i := range 6 {
			files[fmt.Sprintf("file:///f%d.sv", i)] = randomFile(r, i)
		}
		w := newUnitWorkspace(order, files)
		for step := range 8 {
			// One to three files change before the propagation runs.
			for range 1 + r.IntN(3) {
				i := r.IntN(6)
				uri := fmt.Sprintf("file:///f%d.sv", i)
				w.texts[uri] = randomFile(r, i)
				w.ix.SetFile(uri, w.texts[uri])
			}
			for _, u := range w.ix.PropagateMacros(w.read) {
				w.ix.SetFile(u, w.texts[u])
			}
			fresh := newUnitWorkspace(order, w.texts)
			for _, name := range order {
				// What a header declares depends on which of its includers
				// was scanned last, with or without a unit.
				if name == "h.svh" {
					continue
				}
				if got, want := w.names(name), fresh.names(name); got != want {
					var all strings.Builder
					for _, n := range order {
						fmt.Fprintf(&all, "--- %s\n%s", n, w.texts["file:///"+n])
					}
					t.Fatalf("seed %d step %d: %s declares %q, afresh %q\n%s", seed, step, name, got, want, all.String())
				}
			}
		}
	}
}

package sv

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

func liveHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// Editing a large file must not keep its earlier versions alive. A name that
// another file shares stays in the index's cross-file maps (occurrences,
// connections, declarations and the sorted name list) after the version that
// added it is replaced, and svparse may hand out token text that is a slice of
// the whole source, so the index must hold copies of such names.
func TestEditingDoesNotRetainOldVersions(t *testing.T) {
	var b strings.Builder
	for i := 0; b.Len() < 100_000; i++ {
		fmt.Fprintf(&b, "module base_%d(input logic clk, output logic q);\n  logic r_%d;\n  always_ff @(posedge clk) r_%d <= ~r_%d;\n  assign q = r_%d;\nendmodule\n", i, i, i, i, i)
	}
	base := b.String()

	ix := NewIndex()
	ix.SetFile("file:///big.sv", base)
	ix.mu.RLock()
	ix.sortedNamesLocked() // kept up to date from now on, so it holds names too
	ix.mu.RUnlock()
	start := liveHeap()

	const edits = 40
	extra := ""
	for k := range edits {
		// Each version of big.sv adds a module and a named connection that
		// stay, and declares a module that only this version has.
		extra += fmt.Sprintf("\nmodule edit_mod_%d; sub u(.port_%d(x)); endmodule\n", k, k)
		ix.SetFile(fmt.Sprintf("file:///gone_%d.sv", k), fmt.Sprintf("module gone_%d; endmodule\n", k))
		ix.SetFile("file:///big.sv", base+extra+fmt.Sprintf("\nmodule gone_%d; endmodule\n", k))
		// Another file uses the added module and connects the same port.
		ix.SetFile(fmt.Sprintf("file:///user_%d.sv", k), fmt.Sprintf("module user_%d; edit_mod_%d u(); sub v(.port_%d(y)); endmodule\n", k, k, k))
	}
	ix.SetFile("file:///big.sv", base+extra)

	// Keeping every version would cost edits*len(base); what the new files
	// and names themselves take is far below a quarter of that.
	growth := int64(liveHeap()) - int64(start)
	if limit := int64(edits * len(base) / 4); growth > limit {
		t.Errorf("live heap grew by %d bytes over %d edits of a %d byte file, want at most %d", growth, edits, len(base), limit)
	}
	runtime.KeepAlive(ix)
}

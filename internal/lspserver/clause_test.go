package lspserver

import (
	"strings"
	"testing"

	protocol "github.com/tliron/glsp/protocol_3_16"
)

// Every diagnostic shown names the IEEE 1800-2023 clause of its rule, from
// whichever stage of svparse raised it.
func TestDiagnosticsShowTheLRMClause(t *testing.T) {
	for _, tc := range []struct{ name, src, code, clause string }{
		{"syntax", "module m;\n  wire ;\nendmodule\n", "", "(LRM "},
		{"preprocessor", "`ifdef X\nmodule m; endmodule\n", "", "(LRM 22.6)"},
		{"semantic", inputDriven, "assign-to-input", "(LRM 23.3.3)"},
		{"elaboration", "module leaf; endmodule\nmodule m;\n  leaf u(.nosuch(1'b0));\nendmodule\n", "unknown-port", "(LRM 23.3.2.2)"},
		{"lint", "module m;\n  logic [7:0] a;\n  logic [3:0] b;\n  assign a = 8'd1;\n  assign b = a;\nendmodule\n", "width-truncation", "(LRM 10.7)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSemanticHarness(t)
			h.s.sem.SetLint(h.s.lintConfig(h.s.cfg))
			// A file that does not parse gets no semantic pass to wait for.
			if tc.code == "" {
				h.s.publishDiagnostics(h.s.index.SetFile("file:///m.sv", tc.src))
			} else {
				h.set(t, "file:///m.sv", tc.src)
			}
			var found *protocol.Diagnostic
			for _, d := range h.diagnostics("file:///m.sv") {
				if tc.code == "" || d.Code != nil && d.Code.Value == tc.code {
					found = &d
					break
				}
			}
			if found == nil {
				t.Fatalf("no %s diagnostic in %+v", tc.name, h.diagnostics("file:///m.sv"))
			}
			if !strings.Contains(found.Message, tc.clause) || strings.Count(found.Message, "(LRM ") != 1 {
				t.Errorf("message %q, want it to end with %s", found.Message, tc.clause)
			}
		})
	}
}

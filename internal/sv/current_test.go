package sv

import "testing"

func TestScanIsCurrentForUnchangedText(t *testing.T) {
	ix := NewIndex()
	const uri, text = "file:///a.sv", "module a; endmodule\n"
	if ix.ScanIsCurrent(uri, text) {
		t.Fatal("a file never scanned cannot be current")
	}
	ix.SetFile(uri, text)
	if !ix.ScanIsCurrent(uri, text) {
		t.Error("the text just scanned should be current")
	}
	if ix.ScanIsCurrent(uri, "module b; endmodule\n") {
		t.Error("other text should not be current")
	}
	ix.RemoveFile(uri)
	if ix.ScanIsCurrent(uri, text) {
		t.Error("a removed file should not be current")
	}
}

// Each setting a scan reads makes an earlier scan out of date.
func TestScanIsCurrentAfterSettingsChange(t *testing.T) {
	const uri, text = "file:///a.sv", "module a; endmodule\n"
	for name, change := range map[string]func(*Index){
		"defines":  func(ix *Index) { ix.SetInitialMacros(map[string]string{"X": "1"}) },
		"resolver": func(ix *Index) { ix.SetIncludeResolverFactory(nil) },
		"scope":    func(ix *Index) { ix.SetFileScope(uri, FileScope{Reference: true}) },
		"scopes":   func(ix *Index) { ix.ClearFileScopes() },
		"unit":     func(ix *Index) { ix.SetUnit(nil, nil) },
	} {
		ix := NewIndex()
		ix.SetFile(uri, text)
		change(ix)
		if ix.ScanIsCurrent(uri, text) {
			t.Errorf("%s: the scan should be out of date", name)
		}
	}
}

// A macro defined earlier in the compilation unit changes what a later file
// starts from, which makes its scan out of date until it is scanned again.
func TestScanIsCurrentFollowsTheUnit(t *testing.T) {
	w := newUnitWorkspace([]string{"a.sv", "b.sv"}, texts(
		"a.sv", "`define W 1\n",
		"b.sv", "module b; logic [`W:0] x; endmodule\n",
	))
	b := "file:///b.sv"
	if !w.ix.ScanIsCurrent(b, w.texts[b]) {
		t.Fatal("b's scan should be current")
	}
	w.texts["file:///a.sv"] = "`define W 2\n"
	w.ix.SetFile("file:///a.sv", w.texts["file:///a.sv"])
	rescan := w.ix.PropagateMacros(w.read)
	if len(rescan) != 1 || rescan[0] != b {
		t.Fatalf("expected b to be rescanned, got %v", rescan)
	}
	if w.ix.ScanIsCurrent(b, w.texts[b]) {
		t.Error("b's scan should be out of date once it starts from other macros")
	}
	w.ix.SetFile(b, w.texts[b])
	if !w.ix.ScanIsCurrent(b, w.texts[b]) {
		t.Error("b's scan should be current again after its rescan")
	}
}

// A header's entries are written by the scan of a file that includes it, so
// its own last scan no longer stands for what the index holds.
func TestScanIsCurrentForAnIncludedHeader(t *testing.T) {
	files := map[string]string{"defs.svh": "typedef logic [7:0] bus_t;\n"}
	ix := NewIndex()
	ix.SetIncludeResolverFactory(func() IncludeResolver { return &stubResolver{files: files} })
	const top, topText = "file:///top.sv", "`include \"defs.svh\"\nmodule top; endmodule\n"
	ix.SetFile("file:///defs.svh", files["defs.svh"])
	ix.SetFile(top, topText)
	if ix.ScanIsCurrent("file:///defs.svh", files["defs.svh"]) {
		t.Error("the header's own scan was overwritten by its includer's")
	}
	if !ix.ScanIsCurrent(top, topText) {
		t.Error("the includer's scan should be current")
	}
	files["defs.svh"] = "typedef logic [15:0] bus_t;\n"
	if ix.ScanIsCurrent(top, topText) {
		t.Error("the includer's scan should be out of date once the header changed")
	}
}

// Reference membership changes the trees a semantic view sees even
// before any file is scanned again.
func TestReferenceScopeGeneration(t *testing.T) {
	ix := NewIndex()
	const uri = "file:///ref.sv"
	ix.SetFile(uri, "module m; endmodule\n")
	check := func(change func(), changed bool) {
		t.Helper()
		before := ix.ASTGeneration()
		change()
		if after := ix.ASTGeneration(); (after != before) != changed {
			t.Errorf("generation %d to %d, want changed=%t", before, after, changed)
		}
	}
	ref := func() { ix.SetFileScope(uri, FileScope{Reference: true}) }
	check(ref, true)
	check(ref, false)
	check(func() { ix.SetFileScope(uri, FileScope{}) }, true)
	check(ix.ClearFileScopes, false)
	check(ref, true)
	check(ix.ClearFileScopes, true)
}

// A re-read can change the scan settings without changing the membership
// of the design. Switching which file is a reference must change both.
func TestReplaceReferenceScopes(t *testing.T) {
	ix := NewIndex()
	const a, b, text = "file:///a.sv", "file:///b.sv", "module m; endmodule\n"
	ix.SetFileScope(a, FileScope{Reference: true})
	ix.SetFile(a, text)
	ix.SetFile(b, text)
	gen := ix.ASTGeneration()
	ix.SetFileScopes(map[string]FileScope{a: {Reference: true, Macros: map[string]string{"X": ""}}})
	if ix.ASTGeneration() != gen || ix.ScanIsCurrent(a, text) {
		t.Error("changed macros should invalidate the scan but leave the trees alone")
	}
	ix.SetFileScopes(map[string]FileScope{b: {Reference: true}})
	snap := ix.Snapshot()
	if snap.Generation == gen || len(snap.Files) != 1 || snap.Files[0].Path != a {
		t.Errorf("after switching reference files, got %+v", snap)
	}
}

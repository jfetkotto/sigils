package workspace

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	root := t.TempDir()
	contents := "filelists:\n  - products/Spu/SpuTO1/abc/top.f\n"
	if err := os.WriteFile(filepath.Join(root, ConfigFileName), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Filelists) != 1 || cfg.Filelists[0] != "products/Spu/SpuTO1/abc/top.f" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestLoadConfigMissingFileIsNotAnError(t *testing.T) {
	root := t.TempDir()

	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Filelists) != 0 {
		t.Fatalf("expected zero-value config, got %+v", cfg)
	}
}

func TestLoadConfigInvalidYAML(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ConfigFileName), []byte("filelists: [unclosed"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadConfig(root); err == nil {
		t.Fatalf("expected an error for invalid YAML")
	}
}

func TestSemanticDiagnosticsDefaultOnAndCanBeDisabled(t *testing.T) {
	if !(Config{}).SemanticDiagnosticsEnabled() {
		t.Fatal("semantic diagnostics should default to on")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ConfigFileName), []byte("semanticDiagnostics: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SemanticDiagnosticsEnabled() {
		t.Fatal("semanticDiagnostics:false should turn them off")
	}
}

func TestLoadConfigReferenceFilelists(t *testing.T) {
	root := t.TempDir()
	contents := "filelists: [asic/top.f]\nreferenceFilelists:\n  - fpga/top.f\n  - other/top.f\n"
	if err := os.WriteFile(filepath.Join(root, ConfigFileName), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.ReferenceFilelists) != 2 || cfg.ReferenceFilelists[0] != "fpga/top.f" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestCheckAssignmentsIsOptIn(t *testing.T) {
	if (Config{}).CheckAssignmentsEnabled() {
		t.Fatal("checkAssignments should be off by default")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ConfigFileName), []byte("checkAssignments: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.CheckAssignmentsEnabled() {
		t.Fatal("checkAssignments:true should turn the checks on")
	}
}

// semanticTimeLimit is a duration, 30 seconds when absent; "0" is no limit,
// and a value that does not parse or is negative is an error beside the
// default, without spoiling the rest of the file.
func TestSemanticTimeLimit(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Duration
		bad  bool
	}{
		{"", 30 * time.Second, false},
		{"semanticTimeLimit: 90s\n", 90 * time.Second, false},
		{"semanticTimeLimit: 1h\n", time.Hour, false},
		{"semanticTimeLimit: 0\n", 0, false},
		{"semanticTimeLimit: 300\n", 30 * time.Second, true},
		{"semanticTimeLimit: -1m\n", 30 * time.Second, true},
		{"semanticTimeLimit: soon\n", 30 * time.Second, true},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ConfigFileName), []byte("checkAssignments: true\n"+tc.yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(dir)
		if err != nil || !cfg.CheckAssignmentsEnabled() {
			t.Fatalf("%q: %v, %+v", tc.yaml, err, cfg)
		}
		got, err := cfg.SemanticTimeLimitValue()
		if got != tc.want || (err != nil) != tc.bad {
			t.Errorf("%q: %v, %v; want %v, error %v", tc.yaml, got, err, tc.want, tc.bad)
		}
	}
}

package workspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"
)

// ConfigFileName is checked in at the workspace root and names the
// product-specific filelist entry points. Its presence there also doubles
// as the workspace-root marker FindRoot looks for -- see root.go.
const ConfigFileName = ".sigils.yaml"

// Config is the on-disk shape of .sigils.yaml.
type Config struct {
	// Filelists is one or more top-level filelist paths, relative to the
	// workspace root, each a recursive filelist-of-filelists entry point
	// (e.g. "products/Spu/SpuTO1/abc/top.f"). See Discoverer for how
	// they get resolved.
	Filelists []string `yaml:"filelists"`

	// ReferenceFilelists are filelists of a second build over the same
	// sources (an FPGA prototype next to an ASIC netlist, say), relative to
	// the workspace root. Their files are scanned so the names they declare
	// resolve (goto-definition, hover, completion), each under the
	// "+define+" and "+incdir+" of its own filelist. They are kept out of the
	// semantic model and diagnostics, so their defines never change how the
	// files of Filelists are read. A file Filelists reaches stays in that view.
	ReferenceFilelists []string `yaml:"referenceFilelists,omitempty"`

	// SemanticDiagnostics turns the semantic checks (unresolved names,
	// illegal assignments, duplicate definitions and so on) on or off. They
	// are on unless this is false: a workspace whose dependencies are not all
	// in the index may prefer the syntax errors alone.
	SemanticDiagnostics *bool `yaml:"semanticDiagnostics,omitempty"`

	// CheckAssignments adds type checks of continuous and procedural
	// assignments to the semantic diagnostics, made for every instance of the
	// design. Off unless true: on a large design it can add half again to
	// the time of elaboration, and about a third to its memory.
	CheckAssignments *bool `yaml:"checkAssignments,omitempty"`

	// CarryMacros makes a `define in one file of Filelists hold in the files
	// after it, as a compiler given the whole list would. It is on unless this
	// is false, which reads each file on its own with only the "+define+"
	// macros. Library ("-v") and reference files are read on their own either
	// way.
	CarryMacros *bool `yaml:"carryMacros,omitempty"`

	// SemanticTimeLimit is how long one semantic diagnostics pass may run
	// before it is given up, as a Go duration ("30s", "2m"); "0" is no limit.
	// A pass given up publishes nothing and keeps the diagnostics already
	// shown, so the limit never decides what is reported, only whether a
	// design too slow to check is checked again before the workspace changes.
	// Absent, it is DefaultSemanticTimeLimit. It is a string, not a duration,
	// so that a value that does not parse is reported and replaced by the
	// default rather than making the whole file unreadable.
	SemanticTimeLimit *string `yaml:"semanticTimeLimit,omitempty"`

	// SemanticNavigation makes go-to-definition, find-references and rename
	// answer from svparse's semantic model (scopes, imports, instance ports and
	// parameters) instead of by lexical lookup, falling back to the lexical
	// answer, per request, where the model has none (rename also falls back
	// when any indexed file has a syntax error). Off unless true: the lexical lookup
	// works on any text, including a file that is mid-edit, while the model
	// only resolves what parses.
	SemanticNavigation *bool `yaml:"semanticNavigation,omitempty"`

	// SemanticTokens turns semantic highlighting on or off. It is on unless
	// this is false.
	SemanticTokens *bool `yaml:"semanticTokens,omitempty"`

	// Lint tunes the lint rules, which run with the semantic diagnostics
	// (so they stop with them). Absent, every rule runs at its default
	// severity.
	Lint *LintSettings `yaml:"lint,omitempty"`
}

// LintSettings is the "lint" section of .sigils.yaml. Rules maps a rule name
// to "error", "warning", "info", "hint" or "off"; Ignore lists globs of files
// whose findings are dropped. The names are svparse's (`svparse lint
// --list-rules`).
type LintSettings struct {
	Enabled *bool             `yaml:"enabled,omitempty"`
	Rules   map[string]string `yaml:"rules,omitempty"`
	Ignore  []string          `yaml:"ignore,omitempty"`
}

// SemanticNavigationEnabled reports whether definition and references use the
// semantic model first.
func (c Config) SemanticNavigationEnabled() bool {
	return c.SemanticNavigation != nil && *c.SemanticNavigation
}

// CheckAssignmentsEnabled reports whether assignments are type-checked.
func (c Config) CheckAssignmentsEnabled() bool {
	return c.CheckAssignments != nil && *c.CheckAssignments
}

// CarryMacrosEnabled reports whether files share macros.
func (c Config) CarryMacrosEnabled() bool {
	return c.CarryMacros == nil || *c.CarryMacros
}

// SemanticTokensEnabled reports whether semantic highlighting is on.
func (c Config) SemanticTokensEnabled() bool {
	return c.SemanticTokens == nil || *c.SemanticTokens
}

// LintEnabled reports whether lint findings are published.
func (c Config) LintEnabled() bool {
	return c.Lint == nil || c.Lint.Enabled == nil || *c.Lint.Enabled
}

// DefaultSemanticTimeLimit is the SemanticTimeLimit of a workspace that sets
// none. The slowest full passes measured on real designs finish in a few
// seconds, so this leaves a wide margin while stopping a runaway design
// (elaboration that would run for minutes) from holding a processor with
// nothing to show for it when no edit comes to cancel it.
const DefaultSemanticTimeLimit = "30s"

// SemanticTimeLimitValue is SemanticTimeLimit as a duration, 0 for no limit.
// A value that is not a duration, or is negative, is an error, with the
// default returned beside it.
func (c Config) SemanticTimeLimitValue() (time.Duration, error) {
	def, _ := time.ParseDuration(DefaultSemanticTimeLimit)
	if c.SemanticTimeLimit == nil {
		return def, nil
	}
	d, err := time.ParseDuration(*c.SemanticTimeLimit)
	if err == nil && d < 0 {
		err = errors.New("semanticTimeLimit: negative duration " + *c.SemanticTimeLimit)
	}
	if err != nil {
		return def, err
	}
	return d, nil
}

// SemanticDiagnosticsEnabled reports whether semantic diagnostics are on.
func (c Config) SemanticDiagnosticsEnabled() bool {
	return c.SemanticDiagnostics == nil || *c.SemanticDiagnostics
}

// LoadConfig reads .sigils.yaml from root. A missing config file is not an
// error -- it yields a zero-value Config (no filelists configured), since
// the server should still run without one.
func LoadConfig(root string) (Config, error) {
	data, err := os.ReadFile(filepath.Join(root, ConfigFileName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Config{}, nil
		}
		return Config{}, err
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

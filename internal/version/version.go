// Package version reports which release of sigils this binary is. The git
// tag is the only place a version is written down: release builds get it
// through ldflags, and "go install ...@vX.Y.Z" or a build from a tagged
// checkout get it from the Go toolchain's build info.
package version

import "runtime/debug"

// version is set at link time by release builds:
//
//	-ldflags "-X github.com/jfetkotto/sigils/internal/version.version=v1.2.3"
var version string

// String returns the release this binary was built from, such as "v0.1.0",
// a pseudo-version for an untagged commit, or "(devel)" when neither the
// linker nor the toolchain recorded one.
func String() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(devel)"
}

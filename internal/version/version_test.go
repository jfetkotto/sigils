package version

import "testing"

func TestStringPrefersLinkerValue(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })

	version = "v9.9.9"
	if got := String(); got != "v9.9.9" {
		t.Errorf("String() = %q, want the -X value v9.9.9", got)
	}
}

func TestStringFallsBackWhenUnset(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })

	version = ""
	if got := String(); got == "" {
		t.Error("String() is empty; want build info or (devel)")
	}
}

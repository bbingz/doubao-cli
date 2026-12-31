package procname

import (
	"runtime"
	"strings"
	"testing"
)

func TestDefaultIsNonEmptyAndSafe(t *testing.T) {
	name := Default()
	if name == "" {
		t.Fatal("Default() returned an empty process name")
	}
	if strings.ContainsAny(name, `/\`) {
		t.Fatalf("Default() = %q contains a path separator", name)
	}
	if runtime.GOOS == "linux" && len(name) > 15 {
		t.Fatalf("Default() = %q exceeds Linux comm limit (15 bytes)", name)
	}
}

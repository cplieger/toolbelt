//go:build linux

package pin

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestPinLinksNoEngineDependency pins N1: a program that imports only pin
// links no third-party module but hashicorp/go-version, which internal/retain
// needs.
func TestPinLinksNoEngineDependency(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command on PATH")
	}
	cmd := exec.CommandContext(t.Context(), gobin, "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".")
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	allowed := func(dep string) bool {
		return dep == "github.com/hashicorp/go-version" ||
			strings.HasPrefix(dep, "github.com/cplieger/toolbelt/v3/") || strings.HasPrefix(dep, "github.com/cplieger/go/")
	}
	for dep := range strings.FieldsSeq(string(out)) {
		if !allowed(dep) {
			t.Errorf("pin links %s, a third-party package", dep)
		}
	}
}

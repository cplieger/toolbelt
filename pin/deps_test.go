//go:build linux

package pin

import (
	"os"
	"os/exec"
	"slices"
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
	allowed := []string{"github.com/cplieger/toolbelt/v3/", "github.com/cplieger/go/", "github.com/hashicorp/go-version"}
	for dep := range strings.FieldsSeq(string(out)) {
		if !slices.ContainsFunc(allowed, func(p string) bool { return strings.HasPrefix(dep, p) }) {
			t.Errorf("pin links %s, a third-party package", dep)
		}
	}
}

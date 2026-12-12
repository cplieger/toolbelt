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
	// A replace keeps the import path and changes who supplies the code, so the
	// supplier (.Module.Replace) is judged too; a directory replace fails.
	format := "{{if not .Standard}}{{.ImportPath}}{{with .Module}}{{with .Replace}} {{.Path}}{{end}}{{end}}\n{{end}}"
	cmd := exec.CommandContext(t.Context(), gobin, "list", "-deps", "-f", format, ".")
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	for line := range strings.Lines(string(out)) {
		for path := range strings.FieldsSeq(line) {
			if !allowedDep(path) {
				t.Errorf("pin links %s, which is third party", strings.TrimSpace(line))
			}
		}
	}
}

// allowedDep reports whether pin may link the package at path: first party
// under either module owner the cplieger libraries publish from, the one third-party
// module internal/retain needs, or the golang.org/x/net and x/text packages
// httpclient's proxy support (httpproxy) links.
func allowedDep(path string) bool {
	return path == "github.com/hashicorp/go-version" ||
		strings.HasPrefix(path, "github.com/cplieger/") || strings.HasPrefix(path, "go.escarcelle.dev/") ||
		strings.HasPrefix(path, "golang.org/x/net/") || strings.HasPrefix(path, "golang.org/x/text/")
}

func TestAllowedDep(t *testing.T) {
	for path, want := range map[string]bool{
		"github.com/cplieger/go/ssrf/v2":         true,
		"github.com/cplieger/toolbelt/v3/pin":    true,
		"github.com/cplieger/another-repo/v2":    true,
		"github.com/CPlieger/another-repo/v2":    false,
		"go.escarcelle.dev/ssrf":                 true,
		"github.com/hashicorp/go-version":        true,
		"go.escarcelle.dev.evil/x":               false,
		"github.com/cplieger-evil/x":             false,
		"github.com/hashicorp/go-version-evil/x": false,
		"golang.org/x/net/http/httpproxy":        true,
		"golang.org/x/text/unicode/norm":         true,
		"golang.org/x/sys/unix":                  false,
		"golang.org/x/mod/modfile":               false,
		"golang.org/x/network/x":                 false,
	} {
		if got := allowedDep(path); got != want {
			t.Errorf("allowedDep(%q) = %v, want %v", path, got, want)
		}
	}
}

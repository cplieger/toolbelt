package toolbelt

import (
	"testing"

	"github.com/cplieger/go/apptest/importrules"
)

// TestPackageLayering pins CONTRIBUTING.md's import rules: only httpapi
// links an HTTP server library, and only cmd/toolcatalog the TOML and YAML
// parsers, directly or through a dependency. NeverReach also refuses the root,
// pin and cmd/toolcatalog importing httpapi itself.
func TestPackageLayering(t *testing.T) {
	var rules []importrules.Rule
	for _, lib := range []string{"github.com/cplieger/go/httpserver/...", "github.com/cplieger/go/httpwire/...", "github.com/cplieger/go/sse/..."} {
		rules = append(rules,
			importrules.OnlyFrom(lib, "./httpapi/...").Production().InDependencies().Because("only httpapi serves HTTP"),
			importrules.NeverReach(lib, ".", "./pin/...", "./cmd/toolcatalog/...").Production().Because("only httpapi serves HTTP"))
	}
	for _, parser := range []string{"github.com/BurntSushi/toml/...", "go.yaml.in/yaml/..."} {
		rules = append(rules, importrules.OnlyFrom(parser, "./cmd/toolcatalog/...").Production().InDependencies().Because("only the catalog compiler reads TOML and YAML"))
	}
	importrules.Check(t, rules)
}

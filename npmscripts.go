package toolbelt

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// maxPackageJSON bounds one package.json; the largest of npm's own is 10 KiB.
const maxPackageJSON = 1 << 20

// scriptedPackages names, sorted and each once, the packages of the tree pkg
// heads in modules that npm runs a script of at their installation. npm does
// not say it when it was told to ignore them. A package that cannot be read is
// left out: the answer is a hint for a person.
func scriptedPackages(modules, pkg string) []string {
	var found []string
	var look func(modules, name string)
	look = func(modules, name string) {
		dir := filepath.Join(modules, filepath.FromSlash(name))
		if hasInstallScript(dir) {
			found = append(found, name)
		}
		nested := filepath.Join(dir, "node_modules")
		for _, dep := range packagesIn(nested) {
			look(nested, dep)
		}
	}
	look(modules, pkg)
	slices.Sort(found)
	return slices.Compact(found)
}

// packagesIn lists the packages directly in a node_modules directory, a scoped
// one as @scope/name. Links and npm's own dot entries are none.
func packagesIn(modules string) []string {
	var names []string
	for _, name := range dirsIn(modules) {
		if !strings.HasPrefix(name, "@") {
			names = append(names, name)
			continue
		}
		for _, sub := range dirsIn(filepath.Join(modules, name)) {
			names = append(names, path.Join(name, sub))
		}
	}
	return names
}

func dirsIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	return names
}

// hasInstallScript reports what npm runs in dir at an installation: one of
// three scripts, or node-gyp where a binding.gyp stands and none of the first
// two is set (https://docs.npmjs.com/cli/v11/using-npm/scripts#npm-install).
func hasInstallScript(dir string) bool {
	f, err := os.Open(filepath.Join(dir, "package.json"))
	if err != nil {
		return false
	}
	defer f.Close()
	var p struct {
		Gypfile *bool `json:"gypfile"`
		Scripts struct {
			Preinstall  string `json:"preinstall"`
			Install     string `json:"install"`
			Postinstall string `json:"postinstall"`
		} `json:"scripts"`
	}
	if err := json.NewDecoder(io.LimitReader(f, maxPackageJSON)).Decode(&p); err != nil {
		return false
	}
	if p.Scripts.Preinstall != "" || p.Scripts.Install != "" || p.Scripts.Postinstall != "" {
		return true
	}
	_, err = os.Lstat(filepath.Join(dir, "binding.gyp"))
	return err == nil && (p.Gypfile == nil || *p.Gypfile)
}

// scriptsHint follows a failed install check with what may be its cause, ""
// when every script ran.
func scriptsHint(skipped []string) string {
	switch len(skipped) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("; the install script of %s did not run: set allow_scripts on this tool if you trust it", skipped[0])
	}
	return fmt.Sprintf("; the install scripts of %s did not run: set allow_scripts on this tool if you trust them", strings.Join(skipped, ", "))
}

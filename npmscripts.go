package toolbelt

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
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
	root, err := os.OpenRoot(modules)
	if err != nil {
		return nil
	}
	defer root.Close()
	tree := root.FS()
	var found []string
	var look func(in, name string)
	look = func(in, name string) {
		dir := path.Join(in, name)
		if hasInstallScript(tree, dir) {
			found = append(found, name)
		}
		nested := path.Join(dir, "node_modules")
		for _, dep := range packagesIn(tree, nested) {
			look(nested, dep)
		}
	}
	look(".", pkg)
	slices.Sort(found)
	return slices.Compact(found)
}

// packagesIn names the packages directly in a node_modules directory, a scoped
// one as @scope/name. Links and npm's own dot entries are none.
func packagesIn(tree fs.FS, modules string) []string {
	var names []string
	for _, name := range dirsIn(tree, modules) {
		if !strings.HasPrefix(name, "@") {
			names = append(names, name)
			continue
		}
		for _, sub := range dirsIn(tree, path.Join(modules, name)) {
			names = append(names, path.Join(name, sub))
		}
	}
	return names
}

func dirsIn(tree fs.FS, dir string) []string {
	entries, err := fs.ReadDir(tree, dir)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			dirs = append(dirs, e.Name())
		}
	}
	return dirs
}

// hasInstallScript reports whether npm runs something in dir at an
// installation: one of three scripts, or node-gyp where a binding.gyp stands
// (https://docs.npmjs.com/cli/v11/using-npm/scripts#npm-install). It reads
// package.json as npm does, which takes a byte-order mark, exact names and any
// value.
func hasInstallScript(tree fs.FS, dir string) bool {
	f, err := tree.Open(path.Join(dir, "package.json"))
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPackageJSON))
	if err != nil {
		return false
	}
	var p struct {
		Gypfile any            `json:"gypfile"`
		Scripts map[string]any `json:"scripts"`
	}
	if json.Unmarshal(stripBOM(data), &p) != nil {
		return false
	}
	for _, name := range []string{"preinstall", fieldInstall, "postinstall"} {
		if script, _ := p.Scripts[name].(string); script != "" {
			return true
		}
	}
	_, err = fs.Stat(tree, path.Join(dir, "binding.gyp"))
	return err == nil && p.Gypfile != false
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

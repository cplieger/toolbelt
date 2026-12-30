package toolbelt

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// relink points the links in bin/ at their files again after ToolsDir was moved:
// a link names its file by the whole path, so it leads nowhere, and claimBin
// would take it for somebody else's. A link that leads to a file is left alone.
func (in *installer) relink() {
	entries, err := os.ReadDir(in.binDir())
	if err != nil {
		return // the first install says why
	}
	done := 0
	for _, entry := range entries {
		link := filepath.Join(in.binDir(), entry.Name())
		target, err := os.Readlink(link)
		if err != nil || linkInto(link, in.linkedTrees()...) {
			continue
		}
		here := in.sameFileHere(target)
		if _, err := os.Stat(link); here == "" || !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := swapLink(link, here); err != nil {
			in.log.Warn("toolbelt: a link in bin/ still leads to the folder the tools were in before", "bin", entry.Name(), "error", err)
			continue
		}
		done++
	}
	if done == 0 {
		return
	}
	if err := fsyncDir(in.binDir()); err != nil {
		in.log.Warn("toolbelt: the links in bin/ may lead to the old folder again after a crash", "error", oserr.Reduce(err))
	}
	in.log.Info("toolbelt: ToolsDir was moved, and the links in bin/ lead to it again", "links", done)
}

// linkedTrees are the trees that links in bin/ lead into.
func (in *installer) linkedTrees() []string {
	return []string{in.optDir(), in.npmDir(), in.pythonDir(), ownDir(in.toolsDir)}
}

// sameFileHere is the file in this ToolsDir that an engine with another one
// links as target, "" for none: what follows the tree's name is the same.
func (in *installer) sameFileHere(target string) string {
	if !filepath.IsAbs(target) {
		return ""
	}
	names := strings.Split(filepath.Clean(target), string(filepath.Separator))
	for i, name := range names {
		for _, tree := range in.linkedTrees() {
			if name != filepath.Base(tree) || i == len(names)-1 {
				continue
			}
			here := filepath.Join(slices.Insert(names[i+1:], 0, tree)...)
			if _, err := os.Lstat(here); err == nil {
				return here
			}
		}
	}
	return ""
}

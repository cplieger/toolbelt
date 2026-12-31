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
// would take it for somebody else's. One that leads to another file than the one
// here is left alone. own are the names in Config.Own, whose links pin made.
func (in *installer) relink(own []string) {
	trees := in.linkedTrees()
	for _, name := range own {
		trees = append(trees, pinVersions(in.toolsDir, name))
	}
	entries, err := os.ReadDir(in.binDir())
	if err != nil {
		return // the first install says why
	}
	done := 0
	for _, entry := range entries {
		link := filepath.Join(in.binDir(), entry.Name())
		target, err := os.Readlink(link)
		if err != nil || linkInto(link, trees...) {
			continue
		}
		here := sameFileHere(target, trees)
		if here == "" || !deadOrSame(link, here) {
			continue
		}
		if err := swapLink(link, here); err != nil {
			in.log.Warn("tools.link.not_moved", "detail", "A command still leads to the folder the tools were in before.", "bin", entry.Name(), "reason", err)
			continue
		}
		done++
	}
	if done == 0 {
		return
	}
	if err := fsyncDir(in.binDir()); err != nil {
		in.log.Warn("tools.link.not_durable", "detail", "The commands lead to the new folder, but after a crash they may lead to the old one again.", "reason", oserr.Reduce(err))
	}
	in.log.Info("tools.link.moved", "detail", "The tools folder was moved, and as many commands as links says lead to it again.", "links", done)
}

// linkedTrees are the trees that links in bin/ lead into.
func (in *installer) linkedTrees() []string {
	return []string{in.optDir(), in.npmDir(), in.pythonDir(), ownDir(in.toolsDir)}
}

// deadOrSame reports whether link leads nowhere or to the very file at here, by
// another path: ToolsDir can still be reached under its old name.
func deadOrSame(link, here string) bool {
	there, err := os.Stat(link)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	mine, err := os.Stat(here)
	return err == nil && os.SameFile(there, mine)
}

// sameFileHere is the file in one of trees that an engine with another ToolsDir
// links as target, "" for none: what follows the tree's name is the same.
func sameFileHere(target string, trees []string) string {
	if !filepath.IsAbs(target) {
		return ""
	}
	names := strings.Split(filepath.Clean(target), string(filepath.Separator))
	for i, name := range names {
		for _, tree := range trees {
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

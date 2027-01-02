package main

import (
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/toolbelt/v3"
)

// Every tool is in one part, and stays there when others come.
func TestPartOf(t *testing.T) {
	c := &toolbelt.Catalog{Entries: map[string]toolbelt.CatalogEntry{}}
	for i := range 100 {
		c.Entries["tool-"+strconv.Itoa(i)] = toolbelt.CatalogEntry{}
	}
	var all []string
	parts := map[string]int{}
	for part := 1; part <= 28; part++ {
		for _, name := range partOf(c, part, 28, []string{""}) {
			all = append(all, name)
			parts[name] = part
		}
	}
	slices.Sort(all)
	if len(all) != 100 || len(slices.Compact(all)) != 100 {
		t.Errorf("the parts hold %d tools, want each of the 100 once", len(all))
	}
	c.Entries["another"] = toolbelt.CatalogEntry{}
	for name, part := range parts {
		if !slices.Contains(partOf(c, part, 28, nil), name) {
			t.Errorf("%s left part %d when another tool came", name, part)
		}
	}
	other := parts["tool-1"]%28 + 1
	if got := partOf(c, other, 28, []string{"tool-1", "nobody"}); !slices.Contains(got, "tool-1") || slices.Contains(got, "nobody") {
		t.Errorf("part %d with tool-1 named = %v, want it, and no tool the catalog lacks", other, got)
	}
}

// An older version that installs does not hide that the newest release lacks the file:
// its maker may have renamed it, and then the catalog has to follow.
func TestTryAll_AnIncompleteRelease(t *testing.T) {
	prev := stdout
	t.Cleanup(func() { stdout = prev })
	stdout = io.Discard
	c := &toolbelt.Catalog{Entries: map[string]toolbelt.CatalogEntry{"a": {Source: "aqua:o/a"}}}
	got := tryAll(c, []string{"a"}, time.Now().Add(time.Hour), func(string) (toolbelt.ToolInfo, error) {
		return toolbelt.ToolInfo{Version: "v1.0.0", IncompleteVersion: "v2.0.0"}, nil
	})
	if want := (tried{Name: "a", Source: "aqua:o/a", Version: "v1.0.0", Error: "v2.0.0 has no file for this machine"}); len(got.Tools) != 1 || got.Tools[0] != want {
		t.Errorf("tryAll = %+v, want %+v", got.Tools, want)
	}
}

// A tool that fails stops nobody, and one whose turn did not come is a failure, so
// that the next run tries it.
func TestTryAll(t *testing.T) {
	prev := stdout
	t.Cleanup(func() { stdout = prev })
	stdout = io.Discard
	c := &toolbelt.Catalog{Generated: "today", Entries: map[string]toolbelt.CatalogEntry{
		"a": {Source: "npm:a"}, "b": {Source: "aqua:o/b"}, "c": {Source: "aqua:o/c"}, "d": {Source: "aqua:o/d"}, "e": {Source: "aqua:o/e"},
	}}
	ok := toolbelt.ToolInfo{Version: "1.0.0", Checksum: "verified", Provenance: "attested"}
	answers := map[string]error{
		"b": errors.New("toolbelt: no version was found"),
		"d": &forgeapi.Error{Kind: forgeapi.KindRateLimited},
	}
	var asked []string
	names := []string{"a", "b", "c", "d", "e"}
	got := tryAll(c, names, time.Now().Add(time.Hour), func(name string) (toolbelt.ToolInfo, error) {
		asked = append(asked, name)
		if err := answers[name]; err != nil {
			return toolbelt.ToolInfo{}, err
		}
		return ok, nil
	})
	want := []tried{
		{Name: "a", Source: "npm:a", Version: "1.0.0", Checksum: "verified", Provenance: "attested"},
		{Name: "b", Source: "aqua:o/b", Error: "no version was found"},
		{Name: "c", Source: "aqua:o/c", Version: "1.0.0", Checksum: "verified", Provenance: "attested"},
		{Name: "d", Source: "aqua:o/d", Error: atLimit},
		{Name: "e", Source: "aqua:o/e", Error: atLimit},
	}
	if got.Catalog != "today" || !slices.Equal(got.Tools, want) {
		t.Errorf("tryAll = %+v, want %+v", got, want)
	}
	if strings.Join(asked, " ") != "a b c d" {
		t.Errorf("asked for %q, want nothing after GitHub's limit", asked)
	}
	asked = nil
	late := tryAll(c, names, time.Now().Add(-time.Second), func(name string) (toolbelt.ToolInfo, error) {
		asked = append(asked, name)
		return ok, nil
	})
	if len(asked) != 0 || len(late.Tools) != len(names) || late.Tools[0].Error != noTime {
		t.Errorf("with no time left, asked for %q and reported %+v; want each tool reported as not tried", asked, late.Tools)
	}
}

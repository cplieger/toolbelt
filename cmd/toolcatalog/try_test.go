package main

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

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

// tryEngineFake installs the tools errs does not name.
type tryEngineFake struct {
	errs    map[string]error
	jobErrs map[string]string
	rows    map[string]toolbelt.ToolInfo
	removed []string
}

func (f *tryEngineFake) Add(_ context.Context, req *toolbelt.AddRequest) (*toolbelt.Job, error) {
	if err := f.errs[req.Name]; err != nil {
		return nil, err
	}
	f.rows[req.Name] = toolbelt.ToolInfo{Name: req.Name, Version: "1.0.0", Checksum: "verified"}
	return &toolbelt.Job{ID: req.Name}, nil
}

func (f *tryEngineFake) Wait(_ context.Context, id string) (*toolbelt.Job, error) {
	if msg := f.jobErrs[id]; msg != "" {
		return &toolbelt.Job{ID: id, State: toolbelt.JobFailed, Error: msg}, nil
	}
	return &toolbelt.Job{ID: id, State: toolbelt.JobDone}, nil
}

func (f *tryEngineFake) Remove(name string) (*toolbelt.Job, []string, error) {
	f.removed = append(f.removed, name)
	delete(f.rows, name)
	return &toolbelt.Job{ID: "remove"}, nil, nil
}

func (f *tryEngineFake) Inventory() (*toolbelt.Inventory, error) {
	inv := &toolbelt.Inventory{}
	for _, row := range f.rows {
		inv.Tools = append(inv.Tools, row)
	}
	return inv, nil
}

func TestTryAll(t *testing.T) {
	prev := stdout
	t.Cleanup(func() { stdout = prev })
	stdout = io.Discard
	c := &toolbelt.Catalog{Generated: "today", Entries: map[string]toolbelt.CatalogEntry{"a": {Source: "npm:a"}, "b": {Source: "aqua:o/b"}, "c": {Source: "aqua:o/c"}}}
	f := &tryEngineFake{
		errs:    map[string]error{"b": errors.New("toolbelt: no version was found")},
		jobErrs: map[string]string{"c": "declared file files[0] missing after extract"},
		rows:    map[string]toolbelt.ToolInfo{},
	}
	got := tryAll(t.Context(), f, c, []string{"a", "b", "c"})
	want := []tried{
		{Name: "a", Source: "npm:a", Version: "1.0.0", Checksum: "verified"},
		{Name: "b", Source: "aqua:o/b", Error: "no version was found"},
		{Name: "c", Source: "aqua:o/c", Version: "1.0.0", Checksum: "verified", Error: "declared file files[0] missing after extract"},
	}
	if got.Catalog != "today" || !slices.Equal(got.Tools, want) || len(got.Untried) != 0 {
		t.Errorf("tryAll = %+v, want %+v", got, want)
	}
	if strings.Join(f.removed, " ") != "a b c" {
		t.Errorf("removed %q, want each tool gone before the next", f.removed)
	}
}

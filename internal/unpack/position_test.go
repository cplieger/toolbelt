package unpack

import (
	"archive/tar"
	"bytes"
	"strings"
	"testing"
)

// TestArchive_RefusalsNameTheEntryByPosition: an entry's name, its link
// target and its parents are archive text, so a refusal names the entry by
// its number in the archive and quotes none of them.
func TestArchive_RefusalsNameTheEntryByPosition(t *testing.T) {
	t.Parallel()
	const m = "MARKER"
	for _, tc := range []struct {
		name    string
		want    string
		ents    []ent
		formats []string
	}{
		{
			name: "a name that leaves the destination", formats: allFmts,
			ents: []ent{reg("ok", "x", 0o644), reg("../"+m, "x", 0o644)},
			want: "unpack: entry 2: the name leaves the destination",
		},
		{
			name: "an overlong name", formats: allFmts,
			ents: []ent{reg(strings.Repeat(m+"/", 700)+"f", "x", 0o644)},
			want: "unpack: entry 1: the name is over 4096 bytes",
		},
		{
			name: "a symlinked parent", formats: allFmts,
			ents: []ent{sym(m, "."), reg(m+"/x", "x", 0o644)},
			want: "unpack: entry 2: a parent directory is a symlink",
		},
		{
			name: "a parent that is a file", formats: allFmts,
			ents: []ent{reg(m, "x", 0o644), reg(m+"/x", "x", 0o644)},
			want: "unpack: entry 2: a parent directory is not a directory",
		},
		{
			name: "a name taken twice", formats: allFmts,
			ents: []ent{reg(m, "x", 0o644), reg(m, "y", 0o644)},
			want: "unpack: entry 2: openat: file exists",
		},
		{
			name: "a directory over a file", formats: allFmts,
			ents: []ent{reg(m, "x", 0o644), dir(m + "/")},
			want: "unpack: entry 2: the name is already taken",
		},
		{
			name: "a symlink target that leaves", formats: allFmts,
			ents: []ent{sym("l", "../"+m)},
			want: "unpack: entry 1: the symlink target is not a canonical relative path inside the destination",
		},
		{
			name: "a hard link to a missing name", formats: tarFmts,
			ents: []ent{hard("h", m)},
			want: "unpack: entry 1: the hard link target is not a regular file in the destination",
		},
		{
			name: "a FIFO", formats: tarFmts,
			ents: []ent{{typ: tar.TypeFifo, name: m, mode: 0o644}},
			want: "unpack: entry 1: FIFO entries are refused",
		},
		{
			name: "a loop only the tree check sees", formats: allFmts,
			ents: []ent{sym(m+"a", m+"b"), sym(m+"b", m+"a")},
			want: "unpack: a symlink in the unpacked tree does not resolve inside the destination",
		},
	} {
		for _, format := range tc.formats {
			t.Run(tc.name+" "+format, func(t *testing.T) {
				t.Parallel()
				_, err := extract(t, format, archiveOf(t, format, tc.ents...), generous)
				if err == nil || err.Error() != tc.want {
					t.Errorf("Archive = %.200v, want %q", err, tc.want)
				}
			})
		}
	}
}

// TestArchive_EntryNumbersCountTheReaderEntries: a global PAX header is an
// entry of its own, while a GNU long-name record belongs to the entry it
// names, as Go's tar reader returns them.
func TestArchive_EntryNumbersCountTheReaderEntries(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]*tar.Header{
		"after a global header": {Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": "c"}},
		"after a long name":     {Typeflag: tar.TypeReg, Name: strings.Repeat("d", 120), Mode: 0o644, Format: tar.FormatGNU},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			for _, hdr := range []*tar.Header{first, {Typeflag: tar.TypeFifo, Name: "MARKER", Mode: 0o644}} {
				if err := tw.WriteHeader(hdr); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			_, err := extract(t, formatTar, buf.Bytes(), generous)
			if err == nil || err.Error() != "unpack: entry 2: FIFO entries are refused" {
				t.Errorf("Archive = %v, want the FIFO refused as entry 2", err)
			}
		})
	}
}

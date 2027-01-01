package toolbelt

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/pathinside"
	"github.com/cplieger/go/unpack"
)

// installBase stands in for the version directory the containment rule
// guards. The real one is <toolsDir>/opt/<name>/<version>, so it always
// keeps at least the literal "opt" component: validToolName refuses a
// name with a "." or ".." component and validVersionString admits no
// separator, so neither can collapse the join onto "/" or ".".
const installBase = "/opt/toolbelt/opt/rg/14.1.1"

// TestSafeJoin_Containment pins the rule safeJoin enforces on
// files[].src, which arrives from the aqua registry and is therefore
// externally controlled: the join may land strictly beneath the version
// directory and nowhere else. The accepted half is as load-bearing as
// the rejected one — a registry entry whose name merely contains or
// begins with two dots is an ordinary file and must still install.
func TestSafeJoin_Containment(t *testing.T) {
	cases := map[string]struct {
		rel     string
		want    string // "" means the call must fail
		wantErr string
	}{
		// Accepted: lands beneath the base.
		"plain name":              {rel: "rg", want: installBase + "/rg"},
		"nested":                  {rel: "bin/rg", want: installBase + "/bin/rg"},
		"dot-slash prefix":        {rel: "./bin/rg", want: installBase + "/bin/rg"},
		"doubled separator":       {rel: "bin//rg", want: installBase + "/bin/rg"},
		"interior traversal kept": {rel: "bin/../libexec/rg", want: installBase + "/libexec/rg"},

		// Accepted: two dots that are not a traversal component. A
		// substring or leading-".." test would refuse all four.
		"leading dots in a name":  {rel: "..extras/movie.mkv", want: installBase + "/..extras/movie.mkv"},
		"three dots is a name":    {rel: "...", want: installBase + "/..."},
		"interior dots in a name": {rel: "key..v2", want: installBase + "/key..v2"},
		"dots inside a component": {rel: "a..b/c", want: installBase + "/a..b/c"},

		// Rejected: empty.
		"empty": {rel: "", wantErr: "empty path"},

		// Rejected: absolute where a relative name was required. Refused
		// on its own grounds rather than by the containment test, because
		// Clean CLAMPS a traversal at the filesystem root ("/.." cleans
		// to "/") while Join re-attaches it to a relative base.
		"absolute":                {rel: "/etc/passwd", wantErr: "absolute path not allowed"},
		"absolute root traversal": {rel: "/..", wantErr: "absolute path not allowed"},
		"absolute inside base":    {rel: installBase + "/rg", wantErr: "not allowed"},

		// Rejected: traversal out of the base.
		"bare dotdot":       {rel: "..", wantErr: "path escapes install dir"},
		"leading traversal": {rel: "../x", wantErr: "escapes install dir"},
		"double traversal":  {rel: "../../etc/passwd", wantErr: "escapes install dir"},
		"buried traversal":  {rel: "a/../../etc/passwd", wantErr: "escapes install dir"},
		"climb to parent":   {rel: "../", wantErr: "escapes install dir"},

		// Rejected: the prefix sibling — the version directory's name is
		// a prefix of the target's. Reachable only by leaving the base, so
		// a rule that compared strings without a separator would accept it.
		"prefix sibling": {rel: "../14.1.1-evil/rg", wantErr: "escapes install dir"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := safeJoin(installBase, tc.rel)
			switch {
			case tc.wantErr != "":
				if err == nil {
					t.Fatalf("safeJoin(base, %q) = %q, want error %q", tc.rel, got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("safeJoin(base, %q) error = %q, want it to contain %q", tc.rel, err, tc.wantErr)
				}
			case err != nil:
				t.Fatalf("safeJoin(base, %q) = %v, want %q", tc.rel, err, tc.want)
			case got != tc.want:
				t.Errorf("safeJoin(base, %q) = %q, want %q", tc.rel, got, tc.want)
			}
		})
	}
}

// TestSafeJoin_RefusesTheBaseItself pins the half of the rule the
// containment predicate deliberately does NOT carry: Root.Contains
// admits a root as part of its own tree, so insideStrictly tests equality
// separately and safeJoin refuses a name that resolves to the version
// directory rather than to something inside it. Every input here is
// lexically inside the base — "." IS the base.
//
// The refusal is load-bearing rather than tidy: resolveDeclaredFiles chmods
// the result 0o755 and it is published as bin/<name>, so accepting the base
// would chmod the version directory and publish a bin entry pointing at a
// directory, from a value the registry supplies.
func TestSafeJoin_RefusesTheBaseItself(t *testing.T) {
	for _, rel := range []string{".", "./", "a/..", "a/b/../..", "./a/../.", "bin/.."} {
		t.Run(rel, func(t *testing.T) {
			got, err := safeJoin(installBase, rel)
			if err == nil {
				t.Fatalf("safeJoin(base, %q) = %q, want the base itself refused", rel, got)
			}
			if !strings.Contains(err.Error(), "escapes install dir") {
				t.Errorf("safeJoin(base, %q) error = %q, want the escape message", rel, err)
			}
		})
	}
}

// TestInsideStrictly pins the predicate the symlink gate applies to an
// already-resolved path, where no join happens and the name is not the
// caller's to shape.
//
// Two properties beyond plain containment are asserted here. An
// UNCOMPARABLE pair — a relative target against an absolute root — must
// not read as containment; Root.Contains answers false for it, which
// is the refusal the gate previously bought by feeding a ".." sentinel
// through safeJoin. And a target whose name merely starts with the root's
// name is outside: /config/homework is not inside /config/home, the
// separator-precision bug class the predicate exists for.
func TestInsideStrictly(t *testing.T) {
	cases := map[string]struct {
		root   pathinside.Root
		target string
		want   bool
	}{
		"child":                    {root: installBase, target: installBase + "/rg", want: true},
		"grandchild":               {root: installBase, target: installBase + "/bin/rg", want: true},
		"uncleaned child":          {root: installBase, target: installBase + "/./bin/../bin/rg", want: true},
		"base with trailing sep":   {root: installBase + "/", target: installBase + "/rg", want: true},
		"the base itself":          {root: installBase, target: installBase},
		"base written unclean":     {root: installBase, target: installBase + "/bin/.."},
		"parent":                   {root: installBase, target: filepath.Dir(installBase)},
		"unrelated":                {root: installBase, target: "/etc/passwd"},
		"prefix sibling":           {root: installBase, target: installBase + "-evil/rg"},
		"relative against absolut": {root: installBase, target: "rg"},
		"absolute against relativ": {root: "opt/rg/14.1.1", target: installBase + "/rg"},

		// The zero Root contains nothing, which is what makes an unset
		// boundary fail closed rather than confine to the cwd.
		"the zero root": {root: "", target: installBase + "/rg"},

		// The canonical lookalike pair the library exists for.
		"homework is not home":     {root: "/config/home", target: "/config/homework/rg"},
		"home's own child is home": {root: "/config/home", target: "/config/home/rg", want: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := insideStrictly(tc.root, tc.target); got != tc.want {
				t.Errorf("insideStrictly(%q, %q) = %v, want %v", tc.root, tc.target, got, tc.want)
			}
		})
	}
}

// TestResolveDeclaredFiles_RefusesSymlinkEscape drives the containment
// boundary through the real call path, on the two shapes the lexical
// check of files[].src alone cannot see: the declared file exists and its
// name is perfectly well-formed, but the symlink it resolves through
// lands on the version directory itself or on a directory whose name
// merely starts with the version directory's name.
//
// TestInstallAqua_SymlinkEscapeRejected already covers a symlink pointing
// far outside the tree. Both cases here are near misses, and both must be
// refused before the chmod.
func TestResolveDeclaredFiles_RefusesSymlinkEscape(t *testing.T) {
	cases := map[string]struct {
		// linkTarget is resolved against the version directory's parent.
		linkTarget func(versDir string) string
	}{
		"resolves to the version directory": {
			linkTarget: func(versDir string) string { return versDir },
		},
		"resolves to the prefix sibling": {
			linkTarget: func(versDir string) string { return versDir + "-evil" },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// EvalSymlinks the scratch root so a resolved path compares
			// textually against versDir even when TMPDIR is a symlink.
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			in := &installer{toolsDir: dir, output: func(string) {}}
			versDir := filepath.Join(in.optDir(), "rg", "14.1.1")
			if err := os.MkdirAll(filepath.Join(versDir, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			victim := tc.linkTarget(versDir)
			if err := os.MkdirAll(victim, 0o755); err != nil {
				t.Fatal(err)
			}
			// A restrictive mode so a follow-symlink chmod would show.
			if err := os.Chmod(victim, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victim, filepath.Join(versDir, "bin", "rg")); err != nil {
				t.Fatal(err)
			}

			bins, err := in.resolveDeclaredFiles(versDir, &InstallSpec{Files: []AquaFile{{Name: "rg", Src: "bin/rg"}}})
			if err == nil {
				t.Fatalf("resolveDeclaredFiles = %v, want the symlink refused", bins)
			}
			if !strings.Contains(err.Error(), "escapes the install dir via symlink") {
				t.Errorf("error = %q, want the symlink-escape message", err)
			}
			fi, err := os.Stat(victim)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o700 {
				t.Errorf("%s mode = %v, want 0700 (chmod followed the symlink)", victim, fi.Mode().Perm())
			}
		})
	}
}

// FuzzSafeJoin asserts the security invariant on the value the aqua
// registry controls: whatever files[].src holds, an accepted join lands
// strictly beneath the base and a refused one yields no path at all.
//
// The invariant is checked against a filepath.Rel oracle written out
// longhand rather than against pathinside, so the assertion is an
// independent formulation of "strictly beneath" and not a restatement of
// the implementation.
//
// Bug class: traversal that survives or is created by normalization,
// absolute-path smuggling, the prefix sibling, a name that resolves back
// onto the base, and separator confusion in a name that merely contains
// two dots.
func FuzzSafeJoin(f *testing.F) {
	seeds := []string{
		"rg", "bin/rg", "./bin/rg", "bin//rg", "bin/../libexec/rg",
		"", ".", "./", "a/..", "bin/..",
		"..", "../x", "../../etc/passwd", "a/../../etc/passwd",
		"../14.1.1-evil/rg", "..extras/movie.mkv", "...", "key..v2",
		"/etc/passwd", "/..", installBase, installBase + "/rg",
		`a\..\b`, "\x00rg", "rg\n../x",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, rel string) {
		got, err := safeJoin(installBase, rel)
		if err != nil {
			if got != "" {
				t.Fatalf("safeJoin(base, %q) refused but returned %q", rel, got)
			}
			return
		}

		// An accepted name was relative: absoluteness is refused on its
		// own grounds and must never reach the join.
		if filepath.IsAbs(rel) {
			t.Fatalf("safeJoin(base, %q) = %q accepted an absolute name", rel, got)
		}

		// The result is reachable from the base without leaving it, and
		// is not the base itself.
		oracle, rerr := filepath.Rel(installBase, got)
		if rerr != nil {
			t.Fatalf("safeJoin(base, %q) = %q is not comparable to the base: %v", rel, got, rerr)
		}
		if oracle == "." {
			t.Fatalf("safeJoin(base, %q) = %q resolved to the base itself", rel, got)
		}
		if oracle == ".." || strings.HasPrefix(oracle, ".."+string(filepath.Separator)) {
			t.Fatalf("safeJoin(base, %q) = %q leaves the base (rel %q)", rel, got, oracle)
		}

		// The result is already clean, so no later normalization moves it.
		if got != filepath.Clean(got) {
			t.Fatalf("safeJoin(base, %q) = %q is not cleaned", rel, got)
		}
	})
}

// TestCanonicalFormat pins the one vocabulary the extractor switches on: a
// declared short tar spelling lands on the long name, and everything else,
// the empty format and the lz4, sz and br names included, passes through
// untouched: cmp.Or can still see an absent declaration, and a format the
// extractor lacks is refused by the name the definition declared.
func TestCanonicalFormat(t *testing.T) {
	cases := map[string]string{
		"tgz": "tar.gz", "tbz2": "tar.bz2", "tbz": "tar.bz2", "txz": "tar.xz",
		"tlz4": "tlz4", "tsz": "tsz", "tbr": "tbr", "tar.lz4": "tar.lz4", "br": "br",
		"tar.gz": "tar.gz", "tar": "tar", "zip": "zip", "gz": "gz", formatRaw: formatRaw,
		"": "", "cab": "cab",
		// A declared format is spelled exactly; only an asset name's
		// extension is matched without regard to case.
		"TGZ": "TGZ", "Tar.gz": "Tar.gz",
	}
	for in, want := range cases {
		if got := canonicalFormat(in); got != want {
			t.Errorf("canonicalFormat(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestExtractable_RefusesTheRemovedFormats: no lz4, sz or br spelling,
// declared or read off an asset name, resolves to a format the extractor
// opens.
func TestExtractable_RefusesTheRemovedFormats(t *testing.T) {
	for _, f := range []string{"tar.lz4", "tlz4", "tar.sz", "tsz", "tar.br", "tbr", "lz4", "sz", "br", "rar"} {
		if extractable(canonicalFormat(f)) {
			t.Errorf("extractable(canonicalFormat(%q)) = true, want false", f)
		}
		if _, inferred := formatOf("tool." + f); extractable(inferred) && inferred != formatRaw {
			t.Errorf("FormatOf(tool.%s) = %q, want no extractable archive format", f, inferred)
		}
	}
}

// TestExtractArtifact_RefusesAZipOfTooManyEntries: by their number alone, since
// they hold nothing.
func TestExtractArtifact_RefusesAZipOfTooManyEntries(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for i := range maxExtractEntries + 1 {
		if _, err := w.CreateRaw(&zip.FileHeader{Name: strconv.FormatInt(i, 36)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	err := extractArtifact(t.Context(), io.NewSectionReader(bytes.NewReader(b.Bytes()), 0, int64(b.Len())), formatZip, dir, "tool")
	if over, ok := errors.AsType[*unpack.LimitError](err); !ok || over.Limit != unpack.MaxEntries {
		t.Errorf("extractArtifact = %v, want the limit of entries", err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("the refused archive left %d entries, %v", len(left), err)
	}
}

// TestExtractArtifact_RefusesAFormatItCannotExtract pins the fail-closed half
// of inference. A format aqua names but this image has no decompressor for,
// the empty format an earlier resolver could leave behind, and a short
// spelling that never reached canonicalFormat must all stop here: a tarball
// written out as the binary passes the declared-file check whenever the
// declared name is the bare one, and installs an archive on PATH.
func TestExtractArtifact_RefusesAFormatItCannotExtract(t *testing.T) {
	t.Parallel()
	for name, format := range map[string]string{"tar.lz4": "tar.lz4", "br": "br", "empty": "", "tgz": "tgz"} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			artifact := filepath.Join(base, "tool.tar.lz4")
			if err := os.WriteFile(artifact, []byte("not really an archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			destDir := filepath.Join(base, "dest")
			if err := os.Mkdir(destDir, 0o755); err != nil {
				t.Fatal(err)
			}

			err := extractArtifact(t.Context(), openArtifact(t, artifact), format, destDir, "tool")
			if err == nil {
				t.Fatalf("extractArtifact(format %q) = nil, want the unsupported-format refusal", format)
			}
			if want := "unsupported archive format"; err.Error() != want {
				t.Errorf("extractArtifact(format %q) error = %q, want %q", format, err, want)
			}
			entries, rerr := os.ReadDir(destDir)
			if rerr != nil {
				t.Fatal(rerr)
			}
			if len(entries) != 0 {
				t.Errorf("destDir holds %d entries after a refused format, want none: %v", len(entries), entries)
			}
		})
	}
}

// TestExtractArtifact_TarDropsTheArchivedOwner pins that a tar member's
// recorded owner never reaches the installed tree: a release built by some uid
// would otherwise install files owned by that uid, an identity the host may
// give to anyone. Run as root it is the case that matters, since only root
// could restore an owner.
func TestExtractArtifact_TarDropsTheArchivedOwner(t *testing.T) {
	t.Parallel()
	euid, egid := os.Geteuid(), os.Getegid()
	archived := 54321
	if archived == euid || archived == egid {
		archived++
	}
	tarball := ownedTarball(t, archived)
	for name, format := range map[string]string{"tar": formatTar, "tar.gz": formatTarGz} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			artifact := filepath.Join(base, "tool."+name)
			data := tarball
			if format == formatTarGz {
				var buf bytes.Buffer
				zw := gzip.NewWriter(&buf)
				if _, err := zw.Write(tarball); err != nil {
					t.Fatal(err)
				}
				if err := zw.Close(); err != nil {
					t.Fatal(err)
				}
				data = buf.Bytes()
			}
			if err := os.WriteFile(artifact, data, 0o600); err != nil {
				t.Fatal(err)
			}
			destDir := filepath.Join(base, "dest")
			if err := os.Mkdir(destDir, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := extractArtifact(t.Context(), openArtifact(t, artifact), format, destDir, "tool"); err != nil {
				t.Fatalf("extractArtifact(%s): %v", format, err)
			}
			seen := 0
			err := filepath.WalkDir(destDir, func(path string, _ fs.DirEntry, werr error) error {
				if werr != nil || path == destDir {
					return werr
				}
				seen++
				uid, gid := ownerOf(t, path)
				if uid != euid {
					t.Errorf("%s: uid %d, want the extracting uid %d", path, uid, euid)
				}
				if gid == archived {
					t.Errorf("%s: gid %d is the archived group, want the extracting side's", path, gid)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if seen != 3 {
				t.Fatalf("extracted %d entries, want 3 (pkg, pkg/tool, pkg/link)", seen)
			}
		})
	}
}

// ownedTarball returns an uncompressed tar holding a directory, a file and a
// symlink, each recorded as owned by uid and gid id with no owner names, so
// tar resolves the numbers rather than a local account.
func ownedTarball(t *testing.T, id int) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("#!/bin/sh\n")
	for _, h := range []*tar.Header{
		{Typeflag: tar.TypeDir, Name: "pkg/", Mode: 0o755},
		{Typeflag: tar.TypeReg, Name: "pkg/tool", Mode: 0o755, Size: int64(len(body))},
		{Typeflag: tar.TypeSymlink, Name: "pkg/link", Linkname: "tool", Mode: 0o777},
	} {
		h.Uid, h.Gid, h.Format = id, id, tar.FormatPAX
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write(body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// ownerOf returns path's own uid and gid, never a symlink target's.
func ownerOf(t *testing.T, path string) (uid, gid int) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s: no syscall.Stat_t", path)
	}
	return int(st.Uid), int(st.Gid)
}

// TestExtractArtifact_RawLandsAsBinExecMode pins that a plain binary lands
// with its bytes and as binExecMode whatever mode the download carries.
func TestExtractArtifact_RawLandsAsBinExecMode(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	destDir := filepath.Join(base, "dest")
	if err := os.Mkdir(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(base, "rg-download")
	if err := os.WriteFile(artifact, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(artifact, 0o777); err != nil {
		t.Fatal(err)
	}

	if err := extractArtifact(t.Context(), openArtifact(t, artifact), formatRaw, destDir, "rg"); err != nil {
		t.Fatalf("extractArtifact: %v", err)
	}
	fi, err := os.Lstat(filepath.Join(destDir, "rg"))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != binExecMode {
		t.Fatalf("installed binary mode = %v, want %v", got, binExecMode)
	}
	if b, err := os.ReadFile(filepath.Join(destDir, "rg")); err != nil || string(b) != "#!/bin/sh\n" {
		t.Errorf("installed binary = %q, %v; want the artifact's bytes", b, err)
	}
}

// TestResolveDeclaredFiles_BehindALink pins that a tools folder, or opt/ in it,
// may be reached over a link: only a file that leaves the tree is refused.
func TestResolveDeclaredFiles_BehindALink(t *testing.T) {
	disk, tools := t.TempDir(), filepath.Join(t.TempDir(), "tools")
	symlink(t, disk, tools)
	bin := filepath.Join(disk, "opt", "rg", "bin", "rg")
	mkdirs(t, filepath.Dir(bin))
	if err := os.WriteFile(bin, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	in := &installer{toolsDir: tools}
	bins, err := in.resolveDeclaredFiles(filepath.Join(tools, "opt", "rg"), &InstallSpec{Files: []AquaFile{{Name: "rg", Src: "bin/rg"}}})
	if want := filepath.Join("bin", "rg"); err != nil || len(bins) != 1 || bins[0].rel != want {
		t.Errorf("resolveDeclaredFiles = %+v, %v; want %s", bins, err, want)
	}
}

// TestMakeAllExecutable_EnforcesTheStoredExecutableMode pins the same
// property on the publish path, where a declared file's stored mode is
// whatever the filesystem kept: an inheritable group ACE can widen what the
// extraction asked for, and the bin/<name> symlink that follows puts the
// result on PATH. The wider starting mode is real, set on disk and asserted by
// the witness, so enforcement is what brings it back.
func TestMakeAllExecutable_EnforcesTheStoredExecutableMode(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	in := &installer{toolsDir: dir, output: func(string) {}}
	versDir := filepath.Join(in.optDir(), "rg", "14.1.1")
	if err := os.MkdirAll(filepath.Join(versDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	declared := filepath.Join(versDir, "bin", "rg")
	if err := os.WriteFile(declared, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A group-writable executable, the shape an archive member can carry.
	if err := os.Chmod(declared, 0o775); err != nil {
		t.Fatal(err)
	}
	wfi, err := os.Lstat(declared)
	if err != nil {
		t.Fatal(err)
	}
	if wfi.Mode().Perm() != 0o775 {
		t.Fatalf("INVALID: declared file stored %v for a 0775 request; the drift this test "+
			"exists to correct is not present on this filesystem", wfi.Mode().Perm())
	}

	resolved, err := in.resolveDeclaredFiles(versDir, &InstallSpec{Files: []AquaFile{{Name: "rg", Src: "bin/rg"}}})
	if err != nil {
		t.Fatalf("resolveDeclaredFiles: %v", err)
	}
	if want := []declaredBin{{name: "rg", rel: "bin/rg", file: 0}}; !slices.Equal(resolved, want) {
		t.Fatalf("resolveDeclaredFiles = %v, want %v", resolved, want)
	}
	if err := makeAllExecutable(versDir, resolved); err != nil {
		t.Fatalf("makeAllExecutable: %v", err)
	}
	bins, err := in.linkDeclaredBins(versDir, resolved)
	if err != nil {
		t.Fatalf("linkDeclaredBins: %v", err)
	}
	if !slices.Equal(bins, []string{"rg"}) {
		t.Fatalf("linked bins = %v, want [rg]", bins)
	}
	fi, err := os.Lstat(declared)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != binExecMode {
		t.Fatalf("declared file mode = %v, want %v: a group-writable binary was published "+
			"to the PATH dir", got, binExecMode)
	}
	if _, err := os.Lstat(filepath.Join(in.binDir(), "rg")); err != nil {
		t.Fatalf("bin/rg was not published: %v", err)
	}
}

// TestEnforceExecutable_RefusesASymlinkInsteadOfChmodingItsTarget pins the half
// of the change the mode assertions cannot see. os.Chmod resolves the pathname,
// so a symlink left where an installed binary should be made the old code chmod
// whatever it pointed at — 0o755 on somebody else's file, applied by the
// installer. The handle is opened O_NOFOLLOW, so the kernel refuses the name
// outright and the victim keeps its mode.
//
// In the two production callers the target was just created or just resolved, so
// the refusal is a guard against a swap racing those steps rather than a shape
// either call path can reach on its own; the helper is where it is testable.
func TestMakeExecutable_RefusesASymlinkInsteadOfChmodingItsTarget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(victim, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "rg")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}

	err := makeExecutable(link)
	if err == nil {
		t.Fatal("a symlink at the binary name was accepted; want the kernel refusal")
	}
	if !errors.Is(err, syscall.ELOOP) {
		t.Errorf("error = %v, want ELOOP from O_NOFOLLOW", err)
	}
	fi, ferr := os.Lstat(victim)
	if ferr != nil {
		t.Fatal(ferr)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("victim mode = %v, want 0600 untouched: the change followed the symlink", got)
	}
}

// TestResolveDeclaredFiles_SearchSkipsAbsentNames covers the best-effort
// half of the release path. The registry's binary list and the release move
// independently, so a list that has outrun upstream must still install
// what the artifact does contain — llama.cpp declares 22 executables and
// which of them ship varies by release.
//
// The floor is the second half: an install that published NOTHING is a
// failed install however many names it skipped, or the tool reads as
// present with no way to run it.
func TestResolveDeclaredFiles_SearchSkipsAbsentNames(t *testing.T) {
	declared := []AquaFile{{Name: "llama-cli"}, {Name: "llama-server"}, {Name: "llama-bench"}}

	t.Run("some present", func(t *testing.T) {
		in, versDir := searchFixture(t, []string{"llama-cli", "sub/llama-server"}, nil)
		bins, err := in.resolveDeclaredFiles(versDir, &InstallSpec{Files: declared, SearchFiles: true})
		if err != nil {
			t.Fatalf("resolveDeclaredFiles(3 declared, 2 present) = %v, want the present two resolved", err)
		}
		want := []declaredBin{
			{name: "llama-cli", rel: "llama-cli", file: 0},
			{name: "llama-server", rel: "sub/llama-server", file: 1},
		}
		if !slices.Equal(bins, want) {
			t.Errorf("resolveDeclaredFiles(3 declared, 2 present) = %v, want %v", bins, want)
		}
	})

	t.Run("none present", func(t *testing.T) {
		// Two non-executables, so the sole-executable fallback has nothing
		// to take either: with exactly one it would resolve every declared
		// name onto it, which is the SwiftFormat shape, not this one.
		in, versDir := searchFixture(t, nil, []string{"README.md", "LICENSE"})
		bins, err := in.resolveDeclaredFiles(versDir, &InstallSpec{Files: declared, SearchFiles: true})
		if err == nil {
			t.Fatalf("resolveDeclaredFiles(3 declared, 0 present) = %v, want an error", bins)
		}
		if !strings.Contains(err.Error(), "none of the 3 declared executables") {
			t.Errorf("resolveDeclaredFiles(3 declared, 0 present) error = %v, want it to name the count", err)
		}
	})

	// Without search the paths are DECLARATIONS, so a miss stays fatal: an
	// aqua definition is authored against the artifact and a search there
	// would bury a registry bug, or link a same-named file from elsewhere.
	t.Run("no search keeps a miss fatal", func(t *testing.T) {
		in, versDir := searchFixture(t, []string{"sub/llama-cli"}, nil)
		if bins, err := in.resolveDeclaredFiles(versDir, &InstallSpec{Files: declared[:1]}); err == nil {
			t.Errorf("resolveDeclaredFiles(declared but nested, search off) = %v, want an error", bins)
		}
	})
}

// An archive can name each program with the platform it is built for, as the Odin language
// server's does.
func TestResolveDeclaredFiles_NamedWithTheirPlatform(t *testing.T) {
	host := map[string]string{goarchAMD64: "x86_64", goarchARM64: "aarch64"}[runtime.GOARCH]
	foreign := map[string]string{goarchAMD64: "aarch64", goarchARM64: "x86_64"}[runtime.GOARCH]
	for _, tc := range []struct {
		name     string
		files    []string
		declared []string
		want     map[string]string
	}{
		{
			name:     "each program is found",
			files:    []string{"ols-" + host + "-unknown-linux-gnu", "odinfmt-" + host + "-unknown-linux-gnu"},
			declared: []string{"odinfmt", "ols"},
			want:     map[string]string{"ols": "ols-" + host + "-unknown-linux-gnu", "odinfmt": "odinfmt-" + host + "-unknown-linux-gnu"},
		},
		{
			name:     "a longer name is another program",
			files:    []string{"tool-config-linux-" + host, "tool-linux-" + host, "tool-linux-" + host + "-config"},
			declared: []string{"tool"},
			want:     map[string]string{"tool": "tool-linux-" + host},
		},
		{
			name: "none is for this host",
			files: []string{
				"tool-linux-config", "tool-linuxes", "toolbox-linux", "tool-static", "tool-linux-ppc64",
				"tool-" + host + "-pc-windows-msvc.exe", "darwin/tool-" + host, foreign + "/tool-linux",
			},
			declared: []string{"tool"},
		},
		{
			name:     "two fit, and one can be for another processor",
			files:    []string{"tool-linux", "tool-linux-" + host},
			declared: []string{"tool"},
		},
		{
			name:     "beside a program of its plain name the others stay out",
			files:    []string{"odinfmt", "ols-" + host + "-unknown-linux-gnu"},
			declared: []string{"odinfmt", "ols"},
			want:     map[string]string{"odinfmt": "odinfmt"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, tree := searchFixture(t, tc.files, nil)
			spec := &InstallSpec{SearchFiles: true}
			for _, name := range tc.declared {
				spec.Files = append(spec.Files, AquaFile{Name: name})
			}
			bins, err := in.resolveDeclaredFiles(tree, spec)
			if (err != nil) != (tc.want == nil) {
				t.Fatalf("resolveDeclaredFiles(%v) = %v, %v, want %v", tc.files, bins, err, tc.want)
			}
			got := map[string]string{}
			for _, b := range bins {
				got[b.name] = b.rel
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("resolveDeclaredFiles(%v) = %v, want %v", tc.files, got, tc.want)
			}
		})
	}
}

// searchFixture builds an installer over a temp tools dir and writes a
// version tree, returning the installer and that tree. The two file lists
// are kept apart because the search reads the EXECUTE BIT: extraction keeps
// an archive member's execute bits, so a fixture that marks its README
// executable is not the artifact it claims to be.
func searchFixture(t *testing.T, exec, plain []string) (*installer, string) {
	t.Helper()
	toolsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(toolsDir, "bin"), 0o755); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	versDir := filepath.Join(toolsDir, "opt", "llama.cpp", "1.0.0")
	write := func(f string, mode os.FileMode) {
		p := filepath.Join(versDir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("Setup: %v", err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatalf("Setup: %v", err)
		}
	}
	for _, f := range exec {
		write(f, 0o755)
	}
	for _, f := range plain {
		write(f, 0o644)
	}
	return &installer{toolsDir: toolsDir, output: func(string) {}}, versDir
}

// TestExtractArtifact_GrantsNoPrivilegeTheArchiveRecords pins F5's two root
// escalations: GNU tar run as root keeps a member's setuid bit and creates a
// device node the archive declares, whatever --no-same-owner says.
func TestExtractArtifact_GrantsNoPrivilegeTheArchiveRecords(t *testing.T) {
	t.Parallel()
	t.Run("setuid", func(t *testing.T) {
		t.Parallel()
		destDir := extractTestTar(t, &tar.Header{Typeflag: tar.TypeReg, Name: "tool", Mode: 0o4777, Size: 3}, nil)
		fi, err := os.Lstat(filepath.Join(destDir, "tool"))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode(); got&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 || got.Perm() != 0o755 {
			t.Errorf("a 4777 member landed as %v, want -rwxr-xr-x", got)
		}
	})
	t.Run("char device", func(t *testing.T) {
		t.Parallel()
		var extractErr error
		destDir := extractTestTar(t, &tar.Header{Typeflag: tar.TypeChar, Name: "null", Mode: 0o666, Devmajor: 1, Devminor: 3}, &extractErr)
		if extractErr == nil || extractErr.Error() != "unpack: entry 1: device entries are refused" {
			t.Errorf("extractArtifact = %v, want the device entry refused by its position", extractErr)
		}
		if _, err := os.Lstat(filepath.Join(destDir, "null")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(null) = %v, want not-exist: the device node was created", err)
		}
	})
}

// extractTestTar extracts a tar holding hdr (and hdr.Size bytes of body) into a
// fresh directory and returns it. With errp nil any extraction error is fatal;
// otherwise it is stored there.
func extractTestTar(t *testing.T, hdr *tar.Header, errp *error) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(bytes.Repeat([]byte("x"), int(hdr.Size))); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	artifact := filepath.Join(base, "tool.tar")
	if err := os.WriteFile(artifact, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(base, "dest")
	if err := os.Mkdir(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	err := extractArtifact(t.Context(), openArtifact(t, artifact), formatTar, destDir, "tool")
	switch {
	case errp != nil:
		*errp = err
	case err != nil:
		t.Fatalf("extractArtifact: %v", err)
	}
	return destDir
}

// openArtifact opens path the way installFromSpec does, as one descriptor.
func openArtifact(t *testing.T, path string) *io.SectionReader {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return io.NewSectionReader(f, 0, fi.Size())
}

// TestMakeExecutable_TakesWhatTheFilesystemStores pins that only the result
// counts: a share that ignores or refuses the change is fine when its own mode
// lets the file run, and an error when it does not.
func TestMakeExecutable_TakesWhatTheFilesystemStores(t *testing.T) {
	ignore := func(*os.File, os.FileMode) error { return nil }
	refuse := func(f *os.File, _ os.FileMode) error {
		return &os.PathError{Op: "chmod", Path: f.Name(), Err: syscall.EPERM}
	}
	for name, tc := range map[string]struct {
		change func(*os.File, os.FileMode) error
		has    os.FileMode
		want   string
	}{
		"a filesystem that stores it": {(*os.File).Chmod, 0o600, ""},
		"ignored, already executable": {ignore, 0o777, ""},
		"refused, already executable": {refuse, 0o777, ""},
		"ignored, not executable":     {ignore, 0o600, "the filesystem does not let this server run it"},
		"refused, not executable":     {refuse, 0o600, syscall.EPERM.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "rg")
			if err := os.WriteFile(bin, nil, tc.has); err != nil {
				t.Fatal(err)
			}
			orig := changeMode
			t.Cleanup(func() { changeMode = orig })
			changeMode = tc.change
			got := ""
			if err := makeExecutable(bin); err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Errorf("makeExecutable = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMakeExecutable_AsksForThisAccount pins whose right counts: a file that
// only other accounts may run is not executable for its owner.
func TestMakeExecutable_AsksForThisAccount(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may run a file that anybody may run")
	}
	bin := filepath.Join(t.TempDir(), "rg")
	if err := os.WriteFile(bin, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o641); err != nil {
		t.Fatal(err)
	}
	orig := changeMode
	t.Cleanup(func() { changeMode = orig })
	changeMode = func(*os.File, os.FileMode) error { return nil }
	if err := makeExecutable(bin); err == nil {
		t.Error("makeExecutable = nil for a file its owner may not run")
	}
}

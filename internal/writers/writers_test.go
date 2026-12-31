package writers

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/filesafe"
)

func TestWarn(t *testing.T) {
	base := t.TempDir()
	mk := func(name string, mode os.FileMode) string {
		t.Helper()
		dir := filepath.Join(base, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	private, open := mk("private", 0o755), mk("open", 0o757)
	below := mk("open/below", 0o755)
	group := mk("group", 0o775)
	sticky := mk("sticky", os.ModeSticky|0o757)
	for name, tc := range map[string]struct {
		dir  string
		want []string
	}{
		"only this account": {private, nil},
		"everyone":          {open, []string{"tools.folder.writable_by_others", "account=everyone", `through="the directory itself"`, "dir=tools"}},
		"everyone, sticky":  {sticky, []string{"tools.folder.writable_by_others", "account=everyone"}},
		"its group":         {group, []string{"tools.folder.writable_by_others", `account="group `, `through="the directory itself"`}},
		"above it":          {below, []string{"tools.folder.writable_by_others", `through="a directory above it"`}},
		"nothing there":     {filepath.Join(base, "gone"), []string{"tools.folder.writers_unknown", ": no such file or directory\""}},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			log := slog.New(slog.NewTextHandler(&out, nil))
			found := Warn(log, tc.dir, "tools", "")
			if (found == "") != (tc.want == nil) {
				t.Errorf("finding = %q, want one: %v", found, tc.want != nil)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("log = %q, want %q in it", out.String(), want)
				}
			}
			if strings.Contains(out.String(), base) || (tc.want == nil && out.Len() != 0) {
				t.Errorf("log = %q, want no path, and nothing for no finding", out.String())
			}
			out.Reset()
			if again := Warn(log, tc.dir, "tools", found); again != found || out.Len() != 0 {
				t.Errorf("the same finding again = %q with %q logged, want %q in silence", again, out.String(), found)
			}
		})
	}
}

func TestWarn_AnotherOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to another account")
	}
	dir := t.TempDir()
	if err := os.Chown(dir, 4242, -1); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if Warn(slog.New(slog.NewTextHandler(&out, nil)), dir, "tools", ""); !strings.Contains(out.String(), `account="user 4242"`) {
		t.Errorf("log = %q, want user 4242 named", out.String())
	}
}

// TestExplain covers the verdicts only root, or a filesystem not at hand, could
// bring about.
func TestExplain(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	depth := strings.Count(dir, "/")
	for name, tc := range map[string]struct {
		verdict         error
		dir, who, where string
		unknown         string
	}{
		"nobody":             {dir: dir},
		"an owner":           {verdict: &filesafe.CustodyError{Kind: filesafe.CustodyOwner, Principal: filesafe.PrincipalNamedUser, ID: 4242, Depth: depth}, dir: dir, who: "user 4242", where: "the directory itself"},
		"a group in a list":  {verdict: &filesafe.CustodyError{Kind: filesafe.CustodyWriter, Principal: filesafe.PrincipalNamedGroup, ID: 568, Depth: depth - 1}, dir: dir, who: "group 568", where: "a directory above it"},
		"a sticky directory": {verdict: &filesafe.CustodyError{Kind: filesafe.CustodyStickyControl, Principal: filesafe.PrincipalEveryone, ID: -1, Depth: depth - 1}, dir: dir, who: "everyone", where: "a directory above it"},
		"a link's owner":     {verdict: &filesafe.CustodyError{Kind: filesafe.CustodyLinkOwner, Principal: filesafe.PrincipalNamedUser, ID: 7, Depth: 1}, dir: link, who: "user 7", where: "a link on its path"},
		"behind a link":      {verdict: &filesafe.CustodyError{Kind: filesafe.CustodyWriter, Principal: filesafe.PrincipalEveryone, ID: -1, Depth: depth}, dir: link, who: "everyone", where: "a directory on its path"},
		"no owner":           {verdict: &filesafe.CustodyError{Kind: filesafe.CustodyOwner, ID: -1, Depth: depth}, dir: dir, unknown: "the filesystem reports no owner"},
		"another failure":    {verdict: syscall.EIO, dir: dir, unknown: syscall.EIO.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			who, where, err := explain(tc.verdict, tc.dir)
			got := ""
			if err != nil {
				got = err.Error()
			}
			if who != tc.who || where != tc.where || got != tc.unknown {
				t.Errorf("explain = %q, %q, %q; want %q, %q, %q", who, where, got, tc.who, tc.where, tc.unknown)
			}
		})
	}
}

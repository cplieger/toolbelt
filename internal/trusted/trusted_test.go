//go:build linux

package trusted_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/trusted"
)

// stranger is a uid no test process holds.
const stranger = 54321

// TestRefusalNamesTrustedUIDsForAnUndeclaredUser pins the one case the setting is
// named in: filesafe refuses a user while nothing is declared, and its hint is
// completed with toolbelt's setting. With any user declared, filesafe gives no
// hint and nothing is added.
func TestRefusalNamesTrustedUIDsForAnUndeclaredUser(t *testing.T) {
	dir := t.TempDir()
	if err := grantUserWrite(dir, stranger); err != nil {
		t.Skipf("this filesystem takes no POSIX.1e list: %v", err)
	}
	refused := fmt.Sprintf("the root fails the custody check: filesafe: not under this process's exclusive control: the directory at depth %d, mode 0775, can be modified by uid %d",
		depth(t, dir), stranger)
	for name, tc := range map[string]struct {
		trust filesafe.Trust
		want  string
	}{
		"nothing declared":      {filesafe.Trust{}, refused + ". If that user is already privileged on this host, declare the user as trusted in TrustedUIDs"},
		"another user declared": {filesafe.Trust{UIDs: []int{stranger + 1}}, refused},
	} {
		t.Run(name, func(t *testing.T) {
			err := trusted.Refusal("the root fails the custody check", tc.trust.CheckCustody(dir, true), tc.trust)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Refusal = %v, want %q", err, tc.want)
			}
			ce, ok := errors.AsType[*filesafe.CustodyError](err)
			if !errors.Is(err, filesafe.ErrNoCustody) || !ok || ce.Kind != filesafe.CustodyWriter || ce.ID != stranger {
				t.Errorf("Refusal(%v) lost the refusal behind it: errors.Is ErrNoCustody %v, *CustodyError %+v",
					err, errors.Is(err, filesafe.ErrNoCustody), ce)
			}
		})
	}
}

// TestRefusalNamesNoSettingForAGroup pins that a group writer, which no
// declaration covers, is not pointed at TrustedUIDs.
func TestRefusalNamesNoSettingForAGroup(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	gid := fi.Sys().(*syscall.Stat_t).Gid
	want := fmt.Sprintf("the root fails the custody check: filesafe: not under this process's exclusive control: the directory at depth %d, mode 0775, can be modified by gid %d",
		depth(t, dir), gid)
	trust := filesafe.Trust{}
	if err := trusted.Refusal("the root fails the custody check", trust.CheckCustody(dir, true), trust); err == nil || err.Error() != want {
		t.Fatalf("Refusal = %v, want %q", err, want)
	}
}

// depth is filesafe's Depth of dir: its physical components below "/".
func depth(t *testing.T, dir string) int {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.FieldsFunc(resolved, func(r rune) bool { return r == '/' }))
}

// grantUserWrite sets path's access list to u::rwx, u:uid:rwx, g::r-x,
// m::rwx, o::r-x.
func grantUserWrite(path string, uid int) error {
	entry := func(tag, perm uint16, id uint32) []byte {
		b := binary.LittleEndian.AppendUint16(nil, tag)
		b = binary.LittleEndian.AppendUint16(b, perm)
		return binary.LittleEndian.AppendUint32(b, id)
	}
	const undefined = 0xFFFFFFFF
	blob := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range [][]byte{
		entry(0x01, 7, undefined), entry(0x02, 7, uint32(uid)), entry(0x04, 5, undefined),
		entry(0x10, 7, undefined), entry(0x20, 5, undefined),
	} {
		blob = append(blob, e...)
	}
	return syscall.Setxattr(path, "system.posix_acl_access", blob, 0)
}

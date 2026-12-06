// Package systembin resolves an image-baked binary from a fixed directory set
// instead of PATH, because the engine's bin/ precedes the system directories
// and lives on the volume. docs/security-model.md states what the pin buys and
// what it cannot.
package systembin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Dirs is the trusted search set, in order. Both entries because a
// consumer image need not be usrmerged; /usr/local/bin is excluded as
// admin-group-writable on some hosts.
//
// A var so a test can point it at a stub; never reassigned in production.
var Dirs = []string{"/usr/bin", "/bin"}

// errNotFound is the resolver's refusal. Unexported: it reaches a consumer as a
// job error's text and neither branches on it.
var errNotFound = errors.New("image-baked binary not found in the trusted system directories")

// Resolve returns the absolute path of an image-baked binary.
//
// It reads no environment, because a settable override would import the very
// property being removed. A miss REFUSES rather than falling back to PATH: a
// fallback at one site voids the pin everywhere, since an attacker picks the
// site. Symlinks are followed — xz ships its tools as links and busybox ships
// everything that way.
func Resolve(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, filepath.Separator) {
		return "", fmt.Errorf("%w: %q is not a bare binary name", errNotFound, name)
	}
	for _, dir := range Dirs {
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		return candidate, nil
	}
	return "", fmt.Errorf("%w. %s is not in %s, and the consumer image must bake it in",
		errNotFound, name, strings.Join(Dirs, " or "))
}

// Has reports whether an image-baked binary is present.
//
// It exists so a presence gate and the spawn it guards ask about the same file;
// they were two independent PATH lookups of one name.
func Has(name string) bool {
	_, err := Resolve(name)
	return err == nil
}

// Command builds a command with argv[0] pinned to the trusted set.
//
// One producer, so the only way left to spawn a system binary by name is a
// direct exec.CommandContext call, which stands out against the calls around it.
// The child's env is the CALLER's to set: what a child resolves for itself
// differs per site, so a default here would silently pick one.
func Command(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
	path, err := Resolve(name)
	if err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, path, args...), nil
}

// EnvPATH returns an environment whose PATH is the trusted set alone, for
// a child needing nothing from the managed tree.
//
// Pinning argv[0] does not pin what the child resolves: a system binary can be
// a script calling others by bare name (/usr/bin/gunzip calls gzip).
func EnvPATH() []string {
	return []string{"PATH=" + strings.Join(Dirs, string(os.PathListSeparator))}
}

// Filter is the decompressor internal/unpack runs for xz and zstd: argv[0]
// pinned and an [EnvPATH] environment.
func Filter(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
	cmd, err := Command(ctx, name, args...)
	if err != nil {
		return nil, err
	}
	cmd.Env = EnvPATH()
	return cmd, nil
}

// PATHFirst returns env with the trusted directories prepended to whatever
// PATH it carries.
//
// Prepended rather than replaced for apt alone: Debian policy lets a dpkg
// maintainer script rely on /usr/sbin, and the ordering already delivers the
// hardening. Leaving bin/ reachable for a name absent from the trusted set costs
// nothing, since every name spawned here is present.
func PATHFirst(env []string) []string {
	trusted := strings.Join(Dirs, string(os.PathListSeparator))
	out := make([]string, 0, len(env)+1)
	inherited := ""
	for _, kv := range env {
		if rest, ok := strings.CutPrefix(kv, "PATH="); ok {
			inherited = rest
			continue
		}
		out = append(out, kv)
	}
	if inherited != "" {
		trusted += string(os.PathListSeparator) + inherited
	}
	return append(out, "PATH="+trusted)
}

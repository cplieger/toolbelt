package toolbelt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// githubFile is a file of a release at github.com.
type githubFile struct{ repo, tag, name string }

// githubFileAt reads a release file's address, and reports false for any other.
// A tag's own slashes may stand in it as they are.
func githubFileAt(address string) (githubFile, bool) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" {
		return githubFile{}, false
	}
	parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	last := len(parts) - 1
	if last < 5 || parts[2] != "releases" || parts[3] != "download" {
		return githubFile{}, false
	}
	tag, terr := url.PathUnescape(strings.Join(parts[4:last], "/"))
	name, nerr := url.PathUnescape(parts[last])
	return githubFile{repo: parts[0] + "/" + parts[1], tag: tag, name: name}, terr == nil && nerr == nil
}

// missingFile is err, a failed download from address, in words where GitHub has
// no such file: its maker left it out or renamed it, or there is no such release.
func missingFile(address string, err error) error {
	file, ok := githubFileAt(address)
	se, answered := errors.AsType[*httpclient.StatusError](err)
	if !ok || !answered || se.Code != http.StatusNotFound {
		return err
	}
	return weburl.Fixed(textsafe.SanitizeSingleLine(fmt.Sprintf(
		"download: GitHub has no file %s in release %s (HTTP 404); the version or the file's name may be wrong", file.name, file.tag,
	)), err)
}

// githubDigest is the SHA-256, in hex, that GitHub computed for spec's release file
// when it was uploaded. It is "" for a file from elsewhere and for one GitHub holds
// without one, as those from before June 2025.
func (in *installer) githubDigest(ctx context.Context, spec *InstallSpec) (string, error) {
	file, ok := githubFileAt(spec.URL)
	if !ok || in.forges.github == nil {
		return "", nil
	}
	rel := spec.release
	if rel == nil {
		read, _, err := in.forges.github.releaseByTag(ctx, file.repo, file.tag)
		if err != nil {
			return "", err
		}
		rel = &read
	}
	for i := range rel.Assets {
		if digest, ok := strings.CutPrefix(rel.Assets[i].Digest, algSHA256+":"); ok && rel.Assets[i].Name == file.name && isHexDigest(digest, 64) {
			return strings.ToLower(digest), nil
		}
	}
	return "", nil
}

// sum is the file's SHA-256.
func (d downloaded) sum() (sum [sha256.Size]byte, err error) {
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(d.data, 0, d.data.Size())); err != nil {
		return sum, oserr.Failure("read the download", err)
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

// compareDigest holds art against want, the SHA-256 that by states for it.
func (in *installer) compareDigest(name, version string, art downloaded, want, by string) (string, error) {
	sum, err := art.sum()
	if err != nil {
		return "", err
	}
	if got := hex.EncodeToString(sum[:]); got != want {
		return "", in.refuseUnverified(name, version, fmt.Errorf("%s states SHA-256 %s for the download, which has %s", by, want, got))
	}
	in.logf("checksum verified (sha256, stated by %s)", by)
	return checksumVerified, nil
}

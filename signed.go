package toolbelt

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/github/attestations"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"github.com/cplieger/toolbelt/v3/internal/provenance"
)

// A publisher that builds on GitHub can let GitHub sign what came out. Who steals
// the publisher's key and uploads a file by hand has no such signature. So a
// version without one, after a version with one, is not taken until a person asks
// for it by name.

// provenanceAttested is ToolStatus.Provenance of a version its publisher's own
// build signed.
const provenanceAttested = "attested"

// checkAttestation is a package var, since no test can have a file that a real
// build signed.
var checkAttestation = provenance.Check

// signedBy asks GitHub about art, downloaded from address for version of t, and
// returns ToolStatus.Provenance. A signature that does not fit is an error. So is
// a missing one, or no answer from GitHub, where st, the version in use, was
// signed and nobody named the tool.
func (e *Engine) signedBy(ctx context.Context, t *Tool, st *ToolStatus, address string, art downloaded) (string, error) {
	file, ok := githubFileAt(address)
	if !ok || e.inst.forges.github == nil {
		return "", nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(art.data, 0, art.data.Size())); err != nil {
		return "", oserr.Failure("read the download", err)
	}
	held := st.Provenance == provenanceAttested && st.sameSource(t) && !e.byName
	statements, err := e.inst.forges.github.attestations(ctx, file.repo, [sha256.Size]byte(h.Sum(nil)))
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err != nil && held:
		return "", fmt.Errorf("GitHub could not be asked who built %s, and the publisher's own build signed %s: %w", t.Version, st.InstalledVersion, err)
	case err != nil:
		e.log.Warn("toolbelt: GitHub could not be asked who built a download", "version", t.Version, "repo", file.repo, "error", err)
		return "", nil
	}
	signed, misfit := anyFits(statements, hex.EncodeToString(h.Sum(nil)))
	switch {
	case signed:
		e.inst.logf("signed by a build of %s on GitHub", file.repo)
		return provenanceAttested, nil
	case misfit != nil:
		return "", checkError{fmt.Errorf("the signature that GitHub holds for %s does not fit: %w", t.Version, misfit)}
	case held:
		return "", checkError{fmt.Errorf("%s has no signature of the publisher's own build, as %s has. An update of this tool by its name takes it all the same", t.Version, st.InstalledVersion)}
	}
	return "", nil
}

// anyFits reports whether one of statements proves the file whose SHA-256 is
// digest, and else why one about it does not.
func anyFits(statements []attestations.Attestation, digest string) (signed bool, misfit error) {
	for i := range statements {
		about, err := checkAttestation(statements[i].Bundle, statements[i].RepositoryID, digest)
		switch {
		case about && err == nil:
			return true, nil
		case about:
			misfit = cmp.Or(misfit, err)
		}
	}
	return false, misfit
}

// attestations is what GitHub holds of builds about the file whose SHA-256 is sum
// in the repository at path.
func (f *forge) attestations(ctx context.Context, path string, sum [sha256.Size]byte) ([]attestations.Attestation, error) {
	c, err := f.client(ctx)
	if err != nil {
		return nil, err
	}
	held, _, err := onRepo(ctx, f, path, func(ctx context.Context, _ ForgeReader, repo forgeapi.RepoRef) ([]attestations.Attestation, *forgeapi.Move, error) {
		page, lerr := attestations.List(ctx, c, repo, sum, attestations.PredicateProvenance)
		if lerr == nil && page.Next != "" {
			return nil, nil, errors.New("GitHub holds more than a hundred statements about this file")
		}
		return page.Items, page.Moved, lerr
	})
	return held, err
}

// client is the *forgeapi.Client behind f's reader, or the engine's own anonymous
// one where the app's reader has none to show (ForgeReader).
func (f *forge) client(ctx context.Context) (*forgeapi.Client, error) {
	switch r := f.passed.(type) {
	case *forgeapi.Client:
		return r, nil
	case interface{ ForgeClient() *forgeapi.Client }:
		if c := r.ForgeClient(); c != nil {
			return c, nil
		}
	}
	return f.anonymous(ctx)
}

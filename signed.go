package toolbelt

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/github/attestations"
	"github.com/cplieger/toolbelt/v3/internal/provenance"
)

// A publisher that builds on GitHub can let GitHub sign what came out. Who steals
// the publisher's key and uploads a file by hand has no such signature. So a
// version without one, after a version with one, is not taken until a person asks
// for it by name.

// provenanceAttested is ToolInfo.Provenance of a version its publisher's own build
// signed.
const provenanceAttested = "attested"

func (s *ToolStatus) provenance() string {
	if s.Signed == "" || s.Signed != s.InstalledVersion {
		return ""
	}
	return provenanceAttested
}

// checkAttestation is a package var, since no test can have a file that a real
// build signed.
var checkAttestation = provenance.Check

// signedBy asks GitHub whether the publisher's own build signed art, downloaded
// from address for t's version, and returns the GitHub number of its repository, 0
// for none. A signature that does not fit is an error. So is a missing one, one of
// another repository that has the name now, or no answer from GitHub, where st knows
// a signed version and nobody named the tool.
func (e *Engine) signedBy(ctx context.Context, name string, t *Tool, st *ToolStatus, address string, art downloaded) (int64, error) {
	file, ok := githubFileAt(address)
	held := st.Signed != "" && st.sameSource(t) && !slices.Contains(e.named, name)
	switch {
	case !ok:
		return 0, e.unsigned(name, t, st, held, 0, nil)
	case e.noAnswer && !held:
		return 0, nil
	}
	sum, err := art.sum()
	if err != nil {
		return 0, err
	}
	statements, err := e.inst.forges.github.attestations(ctx, file.repo, sum)
	e.noAnswer = err != nil
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case err != nil && held:
		return 0, fmt.Errorf("GitHub could not be asked who built %s, and the publisher's own build signed %s: %w", t.Version, st.Signed, err)
	case err != nil:
		e.log.Warn("tools.signature.unknown", "detail", "GitHub could not be asked who built a download.", "version", t.Version, "repo", file.repo, "reason", err)
		return 0, nil
	}
	by, misfit := anyFits(statements, hex.EncodeToString(sum[:]))
	if by != 0 && (!held || by == st.SignedBy) {
		e.inst.logf("signed by a build of %s on GitHub", file.repo)
		return by, nil
	}
	return 0, e.unsigned(name, t, st, held, by, misfit)
}

// unsigned is why t's version is not taken, nil when it is: by is the repository
// whose build signed it, misfit why a signature proves nothing, and held whether an
// earlier version was signed.
func (e *Engine) unsigned(name string, t *Tool, st *ToolStatus, held bool, by int64, misfit error) error {
	switch {
	case by != 0:
		return e.heldBack(name, t, st, fmt.Sprintf("is signed by a build of another repository that has the name now, number %d at GitHub where it was %d", by, st.SignedBy))
	case misfit != nil:
		return checkError{fmt.Errorf("the signature that GitHub holds for %s does not fit: %w", t.Version, misfit)}
	case held:
		return e.heldBack(name, t, st, "has no signature of the publisher's own build")
	}
	return nil
}

// heldBack is the error of a version that waits for a person, and its line in the
// log.
func (e *Engine) heldBack(name string, t *Tool, st *ToolStatus, why string) error {
	e.log.Warn("tools.version.waits_for_person", "detail", "A new version is left out until somebody asks for this tool by its name, because it "+why+".", "tool", name, "version", t.Version, "signed_before", st.Signed,
		"to_take_it", fmt.Sprintf(`POST {prefix}/update {"names":[%q]}`, name))
	return checkError{fmt.Errorf("%s %s, and the publisher's own build signed %s. An update of this tool by its name takes it all the same", t.Version, why, st.Signed)}
}

// anyFits reports whether one of statements proves the file whose SHA-256 is
// digest, and else why one about it does not.
func anyFits(statements []attestations.Attestation, digest string) (by int64, misfit error) {
	for i := range statements {
		about, err := checkAttestation(statements[i].Bundle, statements[i].RepositoryID, digest)
		switch {
		case about && err == nil:
			return statements[i].RepositoryID, nil
		case about:
			misfit = cmp.Or(misfit, err)
		}
	}
	return 0, misfit
}

// attestations is what GitHub holds of builds about the file whose SHA-256 is sum
// in the repository at path.
func (f *forge) attestations(ctx context.Context, path string, sum [sha256.Size]byte) ([]attestations.Attestation, error) {
	c, err := f.client(ctx)
	if err != nil {
		return nil, err
	}
	held, _, err := onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) ([]attestations.Attestation, *forgeapi.Move, error) {
		if public, ok := r.(*forgeapi.Client); ok {
			c = public // the engine's own, after the sign-in was refused, or c itself
		}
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

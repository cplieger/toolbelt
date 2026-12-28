package provenance

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The bundles in testdata are GitHub's answers of 28 December 2026 to
// GET /repos/{owner}/{repo}/attestations/sha256:{digest}, for a file each of
// ripgrep 16.0.0 and of pnpm.
const (
	ripgrepID     = 53631945
	ripgrepDigest = "165451eaf35f977c0bd6cff1fb93e4fcce0ebd87e90a4b5e976507baf50f4a03"
	pnpmID        = 50565430
	pnpmDigest    = "49c664edfd7c730ef41d70013c70474a852a599e2004cdcc4209a65fda3b3fe4"
)

func testBundle(t testing.TB, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCheck_RealBundles(t *testing.T) {
	changed := func(change func(b *bundle)) []byte {
		var b bundle
		if err := json.Unmarshal(testBundle(t, "ripgrep"), &b); err != nil {
			t.Fatal(err)
		}
		change(&b)
		raw, err := json.Marshal(&b)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for name, tc := range map[string]struct {
		raw     []byte
		id      int64
		digest  string
		other   bool
		wantErr string
	}{
		"ripgrep's own build":      {raw: testBundle(t, "ripgrep"), id: ripgrepID, digest: ripgrepDigest},
		"pnpm's own build":         {raw: testBundle(t, "pnpm"), id: pnpmID, digest: pnpmDigest},
		"nothing changed":          {raw: changed(func(*bundle) {}), id: ripgrepID, digest: ripgrepDigest},
		"GitHub's word on release": {raw: testBundle(t, "pnpm-release"), id: pnpmID, digest: pnpmDigest, other: true},
		"another file":             {raw: testBundle(t, "ripgrep"), id: ripgrepID, digest: pnpmDigest, wantErr: "for another file"},
		"no file":                  {raw: testBundle(t, "ripgrep"), id: ripgrepID, wantErr: "for another file"},
		"another repository":       {raw: testBundle(t, "ripgrep"), id: pnpmID, digest: ripgrepDigest, wantErr: "another repository's build"},
		"a changed text": {raw: changed(func(b *bundle) {
			b.DSSEEnvelope.Payload = []byte(strings.Replace(string(b.DSSEEnvelope.Payload), ripgrepDigest, pnpmDigest, 1))
		}), id: ripgrepID, digest: pnpmDigest, wantErr: "signature does not fit"},
		"another type of text": {raw: changed(func(b *bundle) { b.DSSEEnvelope.PayloadType = "text/plain" }), id: ripgrepID, digest: ripgrepDigest, wantErr: "signature does not fit"},
		"no signature":         {raw: changed(func(b *bundle) { b.DSSEEnvelope.Signatures = nil }), id: ripgrepID, digest: ripgrepDigest, wantErr: "signature does not fit"},
		"no certificate":       {raw: changed(func(b *bundle) { b.VerificationMaterial.Certificate.RawBytes = nil }), id: ripgrepID, digest: ripgrepDigest, other: true},
		"no bundle":            {raw: []byte(`[]`), id: ripgrepID, digest: ripgrepDigest, other: true},
		"null":                 {raw: []byte(`null`), id: ripgrepID, digest: ripgrepDigest, other: true},
	} {
		about, err := Check(tc.raw, tc.id, tc.digest)
		if about == tc.other || (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: Check = %v, %v; want %v, %q", name, about, err, !tc.other, tc.wantErr)
		}
	}
}

// authority signs as Sigstore's does, for certificates of the tests' own.
type authority struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
}

func newAuthority(t *testing.T) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &authority{key: key, cert: cert}
}

// bundle is a statement about digest, signed with a certificate that names who
// vouches and the repository, for the use given.
func (a *authority) bundle(t *testing.T, who, repository, digest string, use x509.ExtKeyUsage) []byte {
	t.Helper()
	field := func(id asn1.ObjectIdentifier, value string) pkix.Extension {
		der, err := asn1.MarshalWithParams(value, "utf8")
		if err != nil {
			t.Fatal(err)
		}
		return pkix.Extension{Id: id, Value: der}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-30 * time.Minute), NotAfter: time.Now().Add(-20 * time.Minute),
		ExtKeyUsage: []x509.ExtKeyUsage{use}, ExtraExtensions: []pkix.Extension{field(oidIssuer, who), field(oidRepositoryID, repository)},
	}, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	var b bundle
	b.VerificationMaterial.Certificate.RawBytes = der
	b.DSSEEnvelope.PayloadType = payloadType
	b.DSSEEnvelope.Payload = fmt.Appendf(nil, `{"_type":%q,"predicateType":%q,"subject":[{"digest":{"sha256":"aa"}},{"digest":{"sha256":%q}}]}`, statementType, predicateType, digest)
	sum := sha256.Sum256(fmt.Appendf(nil, "DSSEv1 %d %s %d %s", len(payloadType), payloadType, len(b.DSSEEnvelope.Payload), b.DSSEEnvelope.Payload))
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	b.DSSEEnvelope.Signatures = append(b.DSSEEnvelope.Signatures, struct {
		Sig []byte `json:"sig"`
	}{sig})
	raw, err := json.Marshal(&b)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestCheck_WhoSigned pins what the certificate must say, with an authority of the
// test's own, since nobody can ask Sigstore's for a false one.
func TestCheck_WhoSigned(t *testing.T) {
	ours, theirs := newAuthority(t), newAuthority(t)
	roots := x509.NewCertPool()
	roots.AddCert(ours.cert)
	const digest = "bb"
	for name, tc := range map[string]struct {
		by      *authority
		who     string
		repo    string
		use     x509.ExtKeyUsage
		wantErr string
		unknown bool // it counts as no signature
	}{
		"a build of the repository": {ours, issuer, "7", x509.ExtKeyUsageCodeSigning, "", false},
		"another authority":         {theirs, issuer, "7", x509.ExtKeyUsageCodeSigning, "", true},
		"a certificate for a site":  {ours, issuer, "7", x509.ExtKeyUsageServerAuth, "", true},
		"an enterprise's address":   {ours, issuer + "/acme", "7", x509.ExtKeyUsageCodeSigning, "", false},
		"an address that begins so": {ours, issuer + ".example.com", "7", x509.ExtKeyUsageCodeSigning, "not signed by a build on GitHub", false},
		"a person's sign-in":        {ours, "https://accounts.google.com", "7", x509.ExtKeyUsageCodeSigning, "not signed by a build on GitHub", false},
		"a build of another one":    {ours, issuer, "77", x509.ExtKeyUsageCodeSigning, "another repository's build", false},
		"a repository without one":  {ours, issuer, "", x509.ExtKeyUsageCodeSigning, "another repository's build", false},
	} {
		about, err := check(tc.by.bundle(t, tc.who, tc.repo, digest, tc.use), 7, digest, roots, x509.NewCertPool())
		if about == tc.unknown || (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: check = %v, %v; want %q", name, about, err, tc.wantErr)
		}
	}
	var b bundle
	if err := json.Unmarshal(ours.bundle(t, issuer, "7", digest, x509.ExtKeyUsageCodeSigning), &b); err != nil {
		t.Fatal(err)
	}
	b.DSSEEnvelope.Payload = bytes.Replace(b.DSSEEnvelope.Payload, []byte("Statement/v1"), []byte("Statement/v2"), 1)
	raw, err := json.Marshal(&b)
	if err != nil {
		t.Fatal(err)
	}
	if about, err := check(raw, 7, digest, roots, x509.NewCertPool()); about || err != nil {
		t.Errorf("a kind of statement this version does not know: check = %v, %v; want it to count as none", about, err)
	}
}

// Whatever comes in, no text but the one that ripgrep's build signed vouches for its
// file.
func FuzzCheck_vouchesForNothingElse(f *testing.F) {
	real := testBundle(f, "ripgrep")
	f.Add(real)
	f.Add(testBundle(f, "pnpm"))
	f.Add(testBundle(f, "pnpm-release"))
	f.Add([]byte(`{"dsseEnvelope":{"payload":"e30="}}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		about, err := Check(raw, ripgrepID, ripgrepDigest)
		if !about || err != nil {
			return
		}
		var got, want bundle
		if json.Unmarshal(raw, &got) != nil || json.Unmarshal(real, &want) != nil {
			t.Fatal("a bundle that cannot be read vouched for a file")
		}
		if string(got.DSSEEnvelope.Payload) != string(want.DSSEEnvelope.Payload) {
			t.Errorf("another text vouched for the file: %q", got.DSSEEnvelope.Payload)
		}
	})
}

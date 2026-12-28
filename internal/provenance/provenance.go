// Package provenance reads GitHub's attestations: a publisher's own build signs
// what it made, with a certificate that names the repository.
package provenance

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	_ "embed" // the two certificates
	"encoding/asn1"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The authority that gives a workflow its certificate, as Sigstore's
// trusted_root.json has it since 13 April 2022
// (https://github.com/sigstore/root-signing). When it changes, no newer signature
// fits until these are replaced.
var (
	//go:embed root.pem
	rootPEM []byte
	//go:embed intermediate.pem
	intermediatePEM []byte
)

// The certificate's fields, each a DER string
// (https://github.com/sigstore/fulcio/blob/main/docs/oid-info.md).
var (
	oidIssuer       = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 8}
	oidRepositoryID = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 15}
)

const (
	issuer        = "https://token.actions.githubusercontent.com"
	payloadType   = "application/vnd.in-toto+json"
	statementType = "https://in-toto.io/Statement/v1"
	predicateType = "https://slsa.dev/provenance/v1"
)

// bundle is what is read of a Sigstore bundle
// (https://github.com/sigstore/protobuf-specs, sigstore_bundle.proto).
type bundle struct {
	VerificationMaterial struct {
		Certificate struct {
			RawBytes []byte `json:"rawBytes"`
		} `json:"certificate"`
	} `json:"verificationMaterial"`
	DSSEEnvelope struct {
		PayloadType string `json:"payloadType"`
		Payload     []byte `json:"payload"`
		Signatures  []struct {
			Sig []byte `json:"sig"`
		} `json:"signatures"`
	} `json:"dsseEnvelope"`
}

// statement is the signed text (https://in-toto.io/Statement/v1).
type statement struct {
	Type          string `json:"_type"`
	PredicateType string `json:"predicateType"`
	Subject       []struct {
		Digest map[string]string `json:"digest"`
	} `json:"subject"`
}

// Check reads one attestation of the file whose SHA-256, in lower-case hex, is
// digest. about is false when it is no statement about a build, such as GitHub's
// own that a release cannot be changed any more, and when this version cannot judge
// it: a newer authority, another kind of key. That says as much as none. Otherwise
// err says why a build of the repository with this GitHub number did not make the
// file, nil when it did.
//
// Sigstore's public log is not asked, so the time of the signature is not proven. A
// certificate is good for ten minutes, but whoever ran code once in the publisher's
// build can have kept its key, and sign with it later.
func Check(raw []byte, repositoryID int64, digest string) (about bool, err error) {
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	if !roots.AppendCertsFromPEM(rootPEM) || !intermediates.AppendCertsFromPEM(intermediatePEM) {
		return true, errors.New("the authority's certificates cannot be read")
	}
	return check(raw, repositoryID, digest, roots, intermediates)
}

func check(raw []byte, repositoryID int64, digest string, roots, intermediates *x509.CertPool) (about bool, err error) {
	var b bundle
	if json.Unmarshal(raw, &b) != nil {
		return false, nil
	}
	var st statement
	if json.Unmarshal(b.DSSEEnvelope.Payload, &st) != nil {
		return false, nil
	}
	if st.Type != statementType || st.PredicateType != predicateType {
		return false, nil
	}
	key, err := signer(b.VerificationMaterial.Certificate.RawBytes, repositoryID, roots, intermediates)
	switch {
	case errors.Is(err, errUnknown):
		return false, nil
	case err != nil:
		return true, err
	}
	env := &b.DSSEEnvelope
	// The signed form of an envelope (https://github.com/secure-systems-lab/dsse).
	signed := sha256.Sum256(fmt.Appendf(nil, "DSSEv1 %d %s %d %s", len(env.PayloadType), env.PayloadType, len(env.Payload), env.Payload))
	if env.PayloadType != payloadType || len(env.Signatures) != 1 || !ecdsa.VerifyASN1(key, signed[:], env.Signatures[0].Sig) {
		return true, errors.New("the signature does not fit")
	}
	for _, s := range st.Subject {
		if digest != "" && s.Digest["sha256"] == digest {
			return true, nil
		}
	}
	return true, errors.New("the signature is for another file")
}

// errUnknown is a certificate that this version cannot judge: of a newer authority,
// or with another kind of key. It says as much as none.
var errUnknown = errors.New("the certificate is not one this version knows")

// signer is the key of the workflow that der was given to, once der comes from the
// authority and names repositoryID.
func signer(der []byte, repositoryID int64, roots, intermediates *x509.CertPool) (*ecdsa.PublicKey, error) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, errUnknown
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates,
		// It was good for ten minutes, long ago.
		CurrentTime: cert.NotBefore.Add(time.Second),
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
	}); err != nil {
		return nil, errUnknown
	}
	// An enterprise can have an address of its own below GitHub's.
	if !strings.HasPrefix(extension(cert, oidIssuer)+"/", issuer+"/") {
		return nil, errors.New("it was not signed by a build on GitHub")
	}
	if extension(cert, oidRepositoryID) != strconv.FormatInt(repositoryID, 10) {
		return nil, errors.New("another repository's build signed it")
	}
	key, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errUnknown
	}
	return key, nil
}

// extension is the string in cert's extension id, "" without one.
func extension(cert *x509.Certificate, id asn1.ObjectIdentifier) string {
	for i := range cert.Extensions {
		if !cert.Extensions[i].Id.Equal(id) {
			continue
		}
		var s string
		if rest, err := asn1.Unmarshal(cert.Extensions[i].Value, &s); err != nil || len(rest) > 0 {
			return ""
		}
		return s
	}
	return ""
}

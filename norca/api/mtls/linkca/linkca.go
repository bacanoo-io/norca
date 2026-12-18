// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package linkca holds the offline part of the link CA of region links: the
// link root, shared by every region and kept outside the clusters, and the
// link intermediate of a region, which the root signs with a name constraint
// so that it can only sign SPIFFE IDs under the region's link trust domain
// (<lowered region>.link).
//
// The package uses the standard library only, so the deployer and the CLI can
// sign without a cluster.
package linkca

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
)

const (
	// trustDomainSuffix follows the lowered region name in a link trust
	// domain.
	trustDomainSuffix = ".link"

	// maxLabelLength is the longest DNS label.
	maxLabelLength = 63

	// rootYears and intermediateYears are the lifetimes of the link root and
	// of a link intermediate.
	rootYears         = 10
	intermediateYears = 2

	// backdate is how far before now a certificate becomes valid, for the
	// clocks of servers that are behind the clock of the signer (the deployer
	// or the operator's machine): an install on a server whose clock is
	// further behind is refused as not yet valid.
	backdate = 5 * time.Minute

	// MaxLeafLifetime bounds the lifetime of a link certificate (a leaf):
	// the servers sign one for leaf_cert_ttl of their mtls block, which has
	// no upper bound, but never for longer than this. After a link root
	// rotation the previous root stays in every link bundle until each leaf
	// of the old intermediates can have expired: the switch, plus this
	// bound, plus a grace.
	MaxLeafLifetime = 24 * time.Hour

	pemCertificate = "CERTIFICATE"
	pemCSR         = "CERTIFICATE REQUEST"
	pemPKCS8Key    = "PRIVATE KEY"
	pemECKey       = "EC PRIVATE KEY"
	pemRSAKey      = "RSA PRIVATE KEY"
)

// TrustDomain returns the link trust domain of a region: the lowered region
// name followed by ".link", for example "us-east.link" for "US-East".
//
// The lowered name must be one DNS label of letters, digits and "-" that
// neither starts nor ends with "-": Envoy refuses a "_" in a name under a
// name constraint, and a "." would put one region's domain under another's
// ("west.link" constrains "eu.west.link" too). Only ASCII is allowed, and it
// is checked before lowering: some other letters lower to ASCII (the Kelvin
// sign to "k", "İ" to "i"), which would give two regions one trust domain.
// The error names the character or the rule that refuses the region.
func TrustDomain(region string) (string, error) {
	if region == "" {
		return "", errors.New("the region name is empty: a link trust domain needs one DNS label of letters, digits and \"-\"")
	}
	for _, r := range region {
		if !isLabelRune(r) && (r < 'A' || r > 'Z') {
			return "", fmt.Errorf("region %q: %q is not allowed in a link trust domain, the region name must be one DNS label of letters, digits and \"-\"",
				region, string(r))
		}
	}
	// Only ASCII is left, which lowers byte for byte.
	label := strings.ToLower(region)
	if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
		return "", fmt.Errorf("region %q: a link trust domain can't start or end with %q", region, "-")
	}
	if len(label) > maxLabelLength {
		return "", fmt.Errorf("region %q: a link trust domain label has at most %d characters, this one has %d",
			region, maxLabelLength, len(label))
	}
	return label + trustDomainSuffix, nil
}

func isLabelRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
}

// CreateRoot creates a new link root valid for 10 years from now (backdated
// by 5 minutes for clocks that are behind): an ECDSA
// P-256 key and a self-signed CA certificate that may sign one level of CAs
// (the intermediates of the regions). It returns the certificate and the
// PKCS #8 key, both in PEM.
func CreateRoot(now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating the root key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	start := now.UTC().Truncate(time.Second)
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "Norca region link root " + start.Format(time.DateOnly),
			Organization: []string{"Norca"},
		},
		NotBefore:             start.Add(-backdate),
		NotAfter:              start.AddDate(rootYears, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            1,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, nil, fmt.Errorf("creating the root certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("encoding the root key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: pemPKCS8Key, Bytes: keyDER}), nil
}

// SignIntermediate signs the link intermediate of a region for the public key
// of a CSR with the link root. The intermediate is valid from 5 minutes
// before now for 2 years from now or until the root expires, whichever comes
// first; it is a CA that signs no
// CA below it, and its critical name constraint permits only URI names under
// the region's link trust domain.
//
// The region comes from the argument, never from the CSR: the subject and
// the names of the CSR are ignored. It returns the intermediate in PEM.
func SignIntermediate(csrPEM, rootCertPEM, rootKeyPEM []byte, region string, now time.Time) ([]byte, error) {
	trustDomain, err := TrustDomain(region)
	if err != nil {
		return nil, err
	}
	csr, err := parseCSR(csrPEM)
	if err != nil {
		return nil, err
	}
	root, err := parseCertificate(rootCertPEM, "root certificate")
	if err != nil {
		return nil, err
	}
	if err := checkRoot(root); err != nil {
		return nil, err
	}
	rootKey, err := parsePrivateKey(rootKeyPEM)
	if err != nil {
		return nil, err
	}
	if !samePublicKey(root.PublicKey, rootKey.Public()) {
		return nil, errors.New("the root key does not match the root certificate")
	}
	start := now.UTC().Truncate(time.Second)
	if !start.Before(root.NotAfter) {
		return nil, fmt.Errorf("the link root expired at %s", root.NotAfter.Format(time.RFC3339))
	}
	notAfter := start.AddDate(intermediateYears, 0, 0)
	if notAfter.After(root.NotAfter) {
		notAfter = root.NotAfter
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "Norca region link CA " + trustDomain,
			Organization: []string{"Norca"},
		},
		NotBefore:                   start.Add(-backdate),
		NotAfter:                    notAfter,
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid:       true,
		IsCA:                        true,
		MaxPathLen:                  0,
		MaxPathLenZero:              true,
		PermittedURIDomains:         []string{trustDomain},
		PermittedDNSDomainsCritical: true, // marks the whole name constraints extension critical
	}
	der, err := x509.CreateCertificate(rand.Reader, template, root, csr.PublicKey, rootKey)
	if err != nil {
		return nil, fmt.Errorf("signing the intermediate: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der}), nil
}

// CheckIntermediate checks a link intermediate before a region installs it:
// it must chain to the link root rootPEM, carry the public key pub (the key
// the region generated for its request), be a CA that signs no CA below it,
// and carry exactly the region's critical name constraint, which permits
// only URI names under the region's link trust domain. Both certificates
// must be valid now: one that is not yet valid gets its own error, which
// names the clocks.
func CheckIntermediate(certPEM, rootPEM []byte, region string, pub crypto.PublicKey) error {
	trustDomain, err := TrustDomain(region)
	if err != nil {
		return err
	}
	cert, err := parseCertificate(certPEM, "intermediate")
	if err != nil {
		return err
	}
	root, err := parseCertificate(rootPEM, "root certificate")
	if err != nil {
		return err
	}
	if pub == nil {
		return errors.New("no public key to compare the intermediate's key with")
	}
	if !samePublicKey(pub, cert.PublicKey) {
		return errors.New("the public key of the intermediate is not the key of the request")
	}
	if err := checkConstraint(cert, trustDomain); err != nil {
		return err
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return errors.New("the intermediate is not a CA certificate")
	}
	// Go's Verify ignores the key usage, Envoy (BoringSSL) refuses every
	// leaf of a CA without certSign.
	if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return errors.New("the intermediate may not sign certificates (no certSign key usage)")
	}
	if cert.MaxPathLen != 0 || !cert.MaxPathLenZero {
		return errors.New("the intermediate must have a path length constraint of 0: it signs no CA below it")
	}
	if err := checkRoot(root); err != nil {
		return err
	}
	// A certificate that starts in the future is almost always a clock of the
	// signer ahead of this one by more than the backdating: say so, instead
	// of the bare chain error of Verify.
	now := time.Now()
	if err := checkStarted(cert, "intermediate", now); err != nil {
		return err
	}
	if err := checkStarted(root, "link root", now); err != nil {
		return err
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return fmt.Errorf("the intermediate does not chain to the link root: %w", err)
	}
	return nil
}

// CheckRoot returns an error unless rootPEM is one PEM certificate of a link
// root: a self-signed CA certificate that may sign intermediates and is
// valid now. The servers check a root they are asked to trust with it, before
// any intermediate of it is installed.
func CheckRoot(rootPEM []byte) error {
	root, err := parseCertificate(rootPEM, "root certificate")
	if err != nil {
		return err
	}
	if err := checkRoot(root); err != nil {
		return err
	}
	if !bytes.Equal(root.RawIssuer, root.RawSubject) {
		return errors.New("the root certificate is not self-signed: its issuer is not its subject")
	}
	if err := root.CheckSignatureFrom(root); err != nil {
		return fmt.Errorf("the root certificate is not self-signed: %w", err)
	}
	now := time.Now()
	if err := checkStarted(root, "link root", now); err != nil {
		return err
	}
	if !now.Before(root.NotAfter) {
		return fmt.Errorf("the link root expired at %s", root.NotAfter.UTC().Format(time.RFC3339))
	}
	return nil
}

// RootFingerprint returns the SHA-256 fingerprint of a root certificate: the
// hash of its DER encoding in lower case hex.
func RootFingerprint(rootPEM []byte) (string, error) {
	root, err := parseCertificate(rootPEM, "root certificate")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(root.Raw)
	return hex.EncodeToString(sum[:]), nil
}

// checkConstraint returns an error unless the only name constraint of cert
// is the critical permitted URI domain trustDomain.
func checkConstraint(cert *x509.Certificate, trustDomain string) error {
	if !slices.Equal(cert.PermittedURIDomains, []string{trustDomain}) {
		return fmt.Errorf("name constraint: the intermediate must permit exactly the URI domain %q, it permits %q",
			trustDomain, cert.PermittedURIDomains)
	}
	if !cert.PermittedDNSDomainsCritical {
		return errors.New("name constraint: the name constraints extension of the intermediate is not critical")
	}
	others := len(cert.PermittedDNSDomains) + len(cert.ExcludedDNSDomains) +
		len(cert.PermittedIPRanges) + len(cert.ExcludedIPRanges) +
		len(cert.PermittedEmailAddresses) + len(cert.ExcludedEmailAddresses) +
		len(cert.ExcludedURIDomains)
	if others > 0 {
		return fmt.Errorf("name constraint: the intermediate must carry only the URI domain %q, it has other constraints", trustDomain)
	}
	return nil
}

// checkStarted returns an error if cert is not yet valid at now. what names
// the certificate in the error.
func checkStarted(cert *x509.Certificate, what string, now time.Time) error {
	if !now.Before(cert.NotBefore) {
		return nil
	}
	return fmt.Errorf("the %s is not yet valid: it starts at %s, the clock here says %s; "+
		"the clock of the signer is ahead of this one by more than %s, sync the clocks and sign again",
		what, cert.NotBefore.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), backdate)
}

// checkRoot returns an error unless root is a CA certificate that may sign
// CA certificates.
func checkRoot(root *x509.Certificate) error {
	if !root.BasicConstraintsValid || !root.IsCA {
		return errors.New("the root certificate is not a CA certificate")
	}
	if root.MaxPathLen == 0 && root.MaxPathLenZero {
		return errors.New("the root certificate has a path length constraint of 0: it can't sign an intermediate")
	}
	if root.KeyUsage != 0 && root.KeyUsage&x509.KeyUsageCertSign == 0 {
		return errors.New("the root certificate may not sign certificates (no certSign key usage)")
	}
	return nil
}

// parseCertificate decodes a PEM file that holds exactly one certificate.
// what names the certificate in errors.
func parseCertificate(data []byte, what string) (*x509.Certificate, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != pemCertificate {
		return nil, fmt.Errorf("the %s must be one PEM encoded %s", what, pemCertificate)
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("the %s must be one PEM encoded %s, found more data after it", what, pemCertificate)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", what, err)
	}
	return cert, nil
}

// parseCSR decodes a PEM certificate signing request and checks its
// signature and key.
func parseCSR(data []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != pemCSR {
		return nil, fmt.Errorf("the CSR must be a PEM encoded %s", pemCSR)
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("invalid CSR: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("invalid CSR signature: %w", err)
	}
	switch pub := csr.PublicKey.(type) {
	case *ecdsa.PublicKey:
		if pub.Curve != elliptic.P256() && pub.Curve != elliptic.P384() {
			return nil, errors.New("the CSR key must use the P-256 or P-384 curve")
		}
	case ed25519.PublicKey:
	case *rsa.PublicKey:
		if pub.N.BitLen() < 2048 {
			return nil, errors.New("the CSR RSA key must have at least 2048 bits")
		}
	default:
		return nil, fmt.Errorf("unsupported CSR key type %T", csr.PublicKey)
	}
	return csr, nil
}

// parsePrivateKey decodes a PEM private key: PKCS #8, or an EC or RSA key in
// their own encodings, as other tools write them.
func parsePrivateKey(data []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("the root key must be a PEM encoded %s", pemPKCS8Key)
	}
	var (
		key any
		err error
	)
	switch block.Type {
	case pemPKCS8Key:
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case pemECKey:
		key, err = x509.ParseECPrivateKey(block.Bytes)
	case pemRSAKey:
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("the root key must be a PEM encoded %s, not %s", pemPKCS8Key, block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("invalid root key: %w", err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("unsupported root key type %T", key)
	}
	return signer, nil
}

// samePublicKey reports whether two public keys are equal. Every public key
// type of the standard library has an Equal method.
func samePublicKey(a, b crypto.PublicKey) bool {
	eq, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && eq.Equal(b)
}

// randomSerial returns a random 127 bit certificate serial number.
func randomSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("generating a serial number: %w", err)
	}
	return serial, nil
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package linkca_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
)

func TestTrustDomain(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		region    string
		expected  string
		errSubstr string
	}{
		{name: "mixed case is lowered", region: "US-East", expected: "us-east.link"},
		{name: "digits", region: "eu2", expected: "eu2.link"},
		{name: "longest label", region: strings.Repeat("a", 63), expected: strings.Repeat("a", 63) + ".link"},
		{name: "underscore", region: "us_east", errSubstr: `"_"`},
		{name: "dot", region: "eu.west", errSubstr: `"."`},
		{name: "leading dash", region: "-us", errSubstr: `"-"`},
		{name: "trailing dash", region: "us-", errSubstr: `"-"`},
		{name: "empty", region: "", errSubstr: "empty"},
		{name: "non ascii letter", region: "zürich", errSubstr: `"ü"`},
		// Unicode letters that lower to ASCII would give two regions one trust
		// domain: the Kelvin sign lowers to "k", "İ" to "i" and a dot.
		{name: "kelvin sign", region: "Kansas", errSubstr: "\"K\""},
		{name: "dotted capital i", region: "İstanbul", errSubstr: `"İ"`},
		{name: "invalid utf-8", region: "us\xffeast", errSubstr: "not allowed"},
		{name: "too long", region: strings.Repeat("a", 64), errSubstr: "63"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := linkca.TrustDomain(tc.region)
			if tc.errSubstr != "" {
				if err == nil {
					t.Fatalf("TrustDomain(%q) = %q, want an error", tc.region, got)
				}
				if !strings.Contains(err.Error(), tc.errSubstr) {
					t.Fatalf("TrustDomain(%q) error %q does not name %s", tc.region, err, tc.errSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("TrustDomain(%q): %v", tc.region, err)
			}
			if got != tc.expected {
				t.Fatalf("TrustDomain(%q) = %q, want %q", tc.region, got, tc.expected)
			}
		})
	}
}

func TestCreateRoot(t *testing.T) {
	t.Parallel()
	now := time.Now()
	certPEM, keyPEM, err := linkca.CreateRoot(now)
	if err != nil {
		t.Fatalf("CreateRoot: %v", err)
	}
	root := parseCert(t, certPEM)
	if !root.IsCA || !root.BasicConstraintsValid {
		t.Fatal("the root is not a CA")
	}
	if root.MaxPathLen != 1 || root.MaxPathLenZero {
		t.Fatalf("MaxPathLen = %d (zero %v), want 1", root.MaxPathLen, root.MaxPathLenZero)
	}
	if err := root.CheckSignatureFrom(root); err != nil {
		t.Fatalf("the root is not self-signed: %v", err)
	}
	pub, ok := root.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		t.Fatalf("root key is %T, want ECDSA P-256", root.PublicKey)
	}
	wantNotAfter := now.UTC().Truncate(time.Second).AddDate(10, 0, 0)
	if !root.NotAfter.Equal(wantNotAfter) {
		t.Fatalf("NotAfter = %v, want %v", root.NotAfter, wantNotAfter)
	}
	// Backdated by 5 minutes, for servers whose clock is behind.
	wantNotBefore := now.UTC().Truncate(time.Second).Add(-5 * time.Minute)
	if !root.NotBefore.Equal(wantNotBefore) {
		t.Fatalf("NotBefore = %v, want %v", root.NotBefore, wantNotBefore)
	}

	block, rest := pem.Decode(keyPEM)
	if block == nil || block.Type != "PRIVATE KEY" || len(strings.TrimSpace(string(rest))) != 0 {
		t.Fatalf("key PEM is not one PRIVATE KEY block: %q", keyPEM)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok || !pub.Equal(signer.Public()) {
		t.Fatal("the key does not match the root certificate")
	}

	// Every root is a new key.
	_, keyPEM2, err := linkca.CreateRoot(now)
	if err != nil {
		t.Fatalf("CreateRoot: %v", err)
	}
	if string(keyPEM2) == string(keyPEM) {
		t.Fatal("two roots share a key")
	}
}

func TestSignIntermediate_ConstraintIsRegion(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ca := newTestRoot(t, now)
	interKey, csrPEM := newCSR(t, "us-east.link")

	interPEM, err := linkca.SignIntermediate(csrPEM, ca.certPEM, ca.keyPEM, "us-east", now)
	if err != nil {
		t.Fatalf("SignIntermediate: %v", err)
	}
	inter := parseCert(t, interPEM)
	if !inter.IsCA || !inter.BasicConstraintsValid {
		t.Fatal("the intermediate is not a CA")
	}
	if inter.MaxPathLen != 0 || !inter.MaxPathLenZero {
		t.Fatalf("MaxPathLen = %d (zero %v), want 0", inter.MaxPathLen, inter.MaxPathLenZero)
	}
	if got := inter.PermittedURIDomains; len(got) != 1 || got[0] != "us-east.link" {
		t.Fatalf("PermittedURIDomains = %q, want [us-east.link]", got)
	}
	if !inter.PermittedDNSDomainsCritical {
		t.Fatal("the name constraints are not critical")
	}
	wantNotAfter := now.UTC().Truncate(time.Second).AddDate(2, 0, 0)
	if !inter.NotAfter.Equal(wantNotAfter) {
		t.Fatalf("NotAfter = %v, want %v", inter.NotAfter, wantNotAfter)
	}
	wantNotBefore := now.UTC().Truncate(time.Second).Add(-5 * time.Minute)
	if !inter.NotBefore.Equal(wantNotBefore) {
		t.Fatalf("NotBefore = %v, want %v", inter.NotBefore, wantNotBefore)
	}
	if !interKey.PublicKey.Equal(inter.PublicKey) {
		t.Fatal("the intermediate does not carry the key of the CSR")
	}

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	intermediates := x509.NewCertPool()
	intermediates.AddCert(inter)
	opts := x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}

	own := newLeaf(t, inter, interKey, "spiffe://us-east.link/ns/default/job/web/group/web")
	if _, err := own.Verify(opts); err != nil {
		t.Fatalf("a leaf of the region is refused: %v", err)
	}
	other := newLeaf(t, inter, interKey, "spiffe://eu-west.link/ns/default/job/web/group/web")
	_, err = other.Verify(opts)
	var invalid x509.CertificateInvalidError
	if !errors.As(err, &invalid) || invalid.Reason != x509.CANotAuthorizedForThisName {
		t.Fatalf("a leaf of another region: got %v, want CANotAuthorizedForThisName", err)
	}
}

func TestSignIntermediate_RegionFromArgument(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ca := newTestRoot(t, now)
	_, csrPEM := newCSR(t, "eu-west.link", "spiffe://eu-west.link")

	interPEM, err := linkca.SignIntermediate(csrPEM, ca.certPEM, ca.keyPEM, "us-east", now)
	if err != nil {
		t.Fatalf("SignIntermediate: %v", err)
	}
	inter := parseCert(t, interPEM)
	if got := inter.PermittedURIDomains; len(got) != 1 || got[0] != "us-east.link" {
		t.Fatalf("PermittedURIDomains = %q, want [us-east.link]", got)
	}
	if len(inter.URIs) != 0 || len(inter.DNSNames) != 0 {
		t.Fatalf("names of the CSR were copied: URIs %v, DNS %v", inter.URIs, inter.DNSNames)
	}
	if strings.Contains(inter.Subject.String(), "eu-west") {
		t.Fatalf("the subject of the CSR was copied: %s", inter.Subject)
	}
	if !strings.Contains(inter.Subject.CommonName, "us-east.link") {
		t.Fatalf("the subject %q does not name the region's trust domain", inter.Subject.CommonName)
	}
}

func TestSignIntermediate_Lifetime(t *testing.T) {
	t.Parallel()
	now := time.Now()

	// A root with one year left caps the intermediate at its expiry.
	old := newTestRoot(t, now.AddDate(-9, 0, 0))
	_, csrPEM := newCSR(t, "us-east.link")
	interPEM, err := linkca.SignIntermediate(csrPEM, old.certPEM, old.keyPEM, "us-east", now)
	if err != nil {
		t.Fatalf("SignIntermediate: %v", err)
	}
	if inter := parseCert(t, interPEM); !inter.NotAfter.Equal(old.cert.NotAfter) {
		t.Fatalf("NotAfter = %v, want the root's %v", inter.NotAfter, old.cert.NotAfter)
	}

	// An expired root signs nothing.
	expired := newTestRoot(t, now.AddDate(-11, 0, 0))
	if _, err := linkca.SignIntermediate(csrPEM, expired.certPEM, expired.keyPEM, "us-east", now); err == nil {
		t.Fatal("an expired root signed an intermediate")
	}
}

func TestSignIntermediate_Refused(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ca := newTestRoot(t, now)
	other := newTestRoot(t, now)
	_, csrPEM := newCSR(t, "us-east.link")
	tampered := tamperCSR(t, csrPEM)

	cases := []struct {
		name      string
		csr       []byte
		rootCert  []byte
		rootKey   []byte
		region    string
		errSubstr string
	}{
		{name: "region with a dot", csr: csrPEM, rootCert: ca.certPEM, rootKey: ca.keyPEM, region: "eu.west", errSubstr: `"."`},
		{name: "region with an underscore", csr: csrPEM, rootCert: ca.certPEM, rootKey: ca.keyPEM, region: "us_east", errSubstr: `"_"`},
		{name: "not a csr", csr: ca.certPEM, rootCert: ca.certPEM, rootKey: ca.keyPEM, region: "us-east", errSubstr: "CERTIFICATE REQUEST"},
		{name: "bad csr signature", csr: tampered, rootCert: ca.certPEM, rootKey: ca.keyPEM, region: "us-east", errSubstr: "signature"},
		{name: "root key of another root", csr: csrPEM, rootCert: ca.certPEM, rootKey: other.keyPEM, region: "us-east", errSubstr: "does not match"},
		{name: "root certificate missing", csr: csrPEM, rootCert: nil, rootKey: ca.keyPEM, region: "us-east", errSubstr: "CERTIFICATE"},
		{name: "root key missing", csr: csrPEM, rootCert: ca.certPEM, rootKey: []byte("junk"), region: "us-east", errSubstr: "PRIVATE KEY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := linkca.SignIntermediate(tc.csr, tc.rootCert, tc.rootKey, tc.region, now)
			if err == nil {
				t.Fatal("SignIntermediate succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tc.errSubstr) {
				t.Fatalf("error %q does not contain %q", err, tc.errSubstr)
			}
		})
	}
}

func TestSignIntermediate_RootWithoutPathLength(t *testing.T) {
	t.Parallel()
	now := time.Now()
	// A root that may not sign CAs below it (MaxPathLen 0).
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "flat root"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	_, csrPEM := newCSR(t, "us-east.link")
	_, err = linkca.SignIntermediate(csrPEM, certPEM, keyPEM, "us-east", now)
	if err == nil {
		t.Fatal("a root with a path length of 0 signed an intermediate")
	}
	if !strings.Contains(err.Error(), "path length constraint of 0") {
		t.Fatalf("error %q does not name the path length", err)
	}
}

func TestCheckIntermediate(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ca := newTestRoot(t, now)
	otherRoot := newTestRoot(t, now)
	interKey, csrPEM := newCSR(t, "us-east.link")
	otherKey, _ := newCSR(t, "us-east.link")

	interPEM, err := linkca.SignIntermediate(csrPEM, ca.certPEM, ca.keyPEM, "us-east", now)
	if err != nil {
		t.Fatalf("SignIntermediate: %v", err)
	}
	westPEM, err := linkca.SignIntermediate(csrPEM, ca.certPEM, ca.keyPEM, "eu-west", now)
	if err != nil {
		t.Fatalf("SignIntermediate: %v", err)
	}

	if err := linkca.CheckIntermediate(interPEM, ca.certPEM, "us-east", interKey.Public()); err != nil {
		t.Fatalf("CheckIntermediate of a good intermediate: %v", err)
	}
	// The region is lowered as everywhere else.
	if err := linkca.CheckIntermediate(interPEM, ca.certPEM, "US-East", interKey.Public()); err != nil {
		t.Fatalf("CheckIntermediate with a mixed case region: %v", err)
	}

	cases := []struct {
		name      string
		cert      []byte
		root      []byte
		region    string
		pub       crypto.PublicKey
		errSubstr string
	}{
		{name: "wrong root", cert: interPEM, root: otherRoot.certPEM, region: "us-east", pub: interKey.Public(), errSubstr: "root"},
		{name: "wrong key", cert: interPEM, root: ca.certPEM, region: "us-east", pub: otherKey.Public(), errSubstr: "key"},
		{name: "no key", cert: interPEM, root: ca.certPEM, region: "us-east", pub: nil, errSubstr: "key"},
		{name: "another region's constraint", cert: westPEM, root: ca.certPEM, region: "us-east", pub: interKey.Public(), errSubstr: "us-east.link"},
		{name: "region with a dot", cert: interPEM, root: ca.certPEM, region: "us.east", pub: interKey.Public(), errSubstr: `"."`},
		{name: "the root itself", cert: ca.certPEM, root: ca.certPEM, region: "us-east", pub: ca.cert.PublicKey, errSubstr: "constraint"},
		{name: "not a certificate", cert: []byte("junk"), root: ca.certPEM, region: "us-east", pub: interKey.Public(), errSubstr: "CERTIFICATE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := linkca.CheckIntermediate(tc.cert, tc.root, tc.region, tc.pub)
			if err == nil {
				t.Fatal("CheckIntermediate accepted it, want an error")
			}
			if !strings.Contains(err.Error(), tc.errSubstr) {
				t.Fatalf("error %q does not contain %q", err, tc.errSubstr)
			}
		})
	}
}

// TestCheckIntermediate_SignerClockAhead checks the clock of the signer
// against the clock of the server that installs: 5 minutes of backdating
// cover a signer up to 5 minutes ahead; a certificate that starts later is
// refused as not yet valid, naming the certificate and the clocks.
func TestCheckIntermediate_SignerClockAhead(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ca := newTestRoot(t, now)
	interKey, csrPEM := newCSR(t, "us-east.link")

	cases := []struct {
		name      string
		root      testRoot
		signedAt  time.Time
		errSubstr string
	}{
		{name: "signer four minutes ahead", root: ca, signedAt: now.Add(4 * time.Minute)},
		{name: "signer ten minutes ahead", root: ca, signedAt: now.Add(10 * time.Minute),
			errSubstr: "the intermediate is not yet valid"},
		{name: "root created ten minutes ahead", root: newTestRoot(t, now.Add(10*time.Minute)), signedAt: now,
			errSubstr: "the link root is not yet valid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			interPEM, err := linkca.SignIntermediate(csrPEM, tc.root.certPEM, tc.root.keyPEM, "us-east", tc.signedAt)
			if err != nil {
				t.Fatalf("SignIntermediate: %v", err)
			}
			err = linkca.CheckIntermediate(interPEM, tc.root.certPEM, "us-east", interKey.Public())
			if tc.errSubstr == "" {
				if err != nil {
					t.Fatalf("CheckIntermediate refused it: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("CheckIntermediate accepted it, want an error")
			}
			for _, want := range []string{tc.errSubstr, "clock of the signer is ahead"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

// TestCheckIntermediate_Shape checks intermediates made by other tooling:
// each case changes one field of an otherwise good intermediate.
func TestCheckIntermediate_Shape(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ca := newTestRoot(t, now)
	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	good := func() *x509.Certificate {
		return &x509.Certificate{
			SerialNumber:                big.NewInt(7),
			Subject:                     pkix.Name{CommonName: "other tooling"},
			NotBefore:                   now.Add(-time.Hour),
			NotAfter:                    now.Add(time.Hour),
			KeyUsage:                    x509.KeyUsageCertSign,
			BasicConstraintsValid:       true,
			IsCA:                        true,
			MaxPathLenZero:              true,
			PermittedURIDomains:         []string{"us-east.link"},
			PermittedDNSDomainsCritical: true,
		}
	}
	cases := []struct {
		name      string
		change    func(*x509.Certificate)
		errSubstr string
	}{
		{name: "good", change: func(*x509.Certificate) {}},
		{name: "extra dns constraint", change: func(c *x509.Certificate) { c.PermittedDNSDomains = []string{"example.com"} }, errSubstr: "other constraints"},
		{name: "extra exclusion", change: func(c *x509.Certificate) { c.ExcludedURIDomains = []string{"x.us-east.link"} }, errSubstr: "other constraints"},
		{name: "constraint not critical", change: func(c *x509.Certificate) { c.PermittedDNSDomainsCritical = false }, errSubstr: "not critical"},
		{name: "no path length constraint", change: func(c *x509.Certificate) { c.MaxPathLenZero = false }, errSubstr: "path length constraint of 0"},
		{name: "path length 1", change: func(c *x509.Certificate) { c.MaxPathLen, c.MaxPathLenZero = 1, false }, errSubstr: "path length constraint of 0"},
		{name: "not a ca", change: func(c *x509.Certificate) { c.IsCA, c.MaxPathLenZero = false, false }, errSubstr: "not a CA"},
		{name: "no certSign", change: func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageDigitalSignature }, errSubstr: "certSign"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmpl := good()
			tc.change(tmpl)
			der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, interKey.Public(), ca.key)
			if err != nil {
				t.Fatal(err)
			}
			certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
			err = linkca.CheckIntermediate(certPEM, ca.certPEM, "us-east", interKey.Public())
			if tc.errSubstr == "" {
				if err != nil {
					t.Fatalf("CheckIntermediate refused a good intermediate: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("CheckIntermediate accepted it, want an error")
			}
			if !strings.Contains(err.Error(), tc.errSubstr) {
				t.Fatalf("error %q does not contain %q", err, tc.errSubstr)
			}
		})
	}
}

func TestRootFingerprint(t *testing.T) {
	t.Parallel()
	ca := newTestRoot(t, time.Now())
	got, err := linkca.RootFingerprint(ca.certPEM)
	if err != nil {
		t.Fatalf("RootFingerprint: %v", err)
	}
	sum := sha256.Sum256(ca.cert.Raw)
	if want := hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("RootFingerprint = %q, want %q", got, want)
	}
	if _, err := linkca.RootFingerprint([]byte("junk")); err == nil {
		t.Fatal("RootFingerprint of junk succeeded")
	}
}

// CheckRoot takes a root CreateRoot made and refuses what the servers must
// not trust as a link root: no certificate, an intermediate, a root that is
// not valid now.
func TestCheckRoot(t *testing.T) {
	t.Parallel()
	now := time.Now()
	root := newTestRoot(t, now)
	if err := linkca.CheckRoot(root.certPEM); err != nil {
		t.Fatalf("CheckRoot of a new root: %v", err)
	}

	_, csrPEM := newCSR(t, "us-east.link")
	interPEM, err := linkca.SignIntermediate(csrPEM, root.certPEM, root.keyPEM, "us-east", now)
	if err != nil {
		t.Fatal(err)
	}
	expired := newTestRoot(t, now.AddDate(-11, 0, 0))
	future := newTestRoot(t, now.Add(time.Hour))

	tests := []struct {
		name     string
		pem      []byte
		expected string
	}{
		{name: "junk", pem: []byte("junk"), expected: "one PEM encoded CERTIFICATE"},
		{name: "two certificates", pem: append(append([]byte{}, root.certPEM...), root.certPEM...), expected: "more data after it"},
		{name: "an intermediate", pem: interPEM, expected: "path length constraint of 0"},
		{name: "expired", pem: expired.certPEM, expected: "the link root expired"},
		{name: "not yet valid", pem: future.certPEM, expected: "not yet valid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := linkca.CheckRoot(tt.pem)
			if err == nil || !strings.Contains(err.Error(), tt.expected) {
				t.Fatalf("CheckRoot = %v, want an error containing %q", err, tt.expected)
			}
		})
	}
}

// testRoot is a link root made by CreateRoot.
type testRoot struct {
	cert    *x509.Certificate
	key     crypto.Signer
	certPEM []byte
	keyPEM  []byte
}

func newTestRoot(t *testing.T, now time.Time) testRoot {
	t.Helper()
	certPEM, keyPEM, err := linkca.CreateRoot(now)
	if err != nil {
		t.Fatalf("CreateRoot: %v", err)
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		t.Fatal("no key PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		t.Fatalf("root key %T is not a signer", key)
	}
	return testRoot{cert: parseCert(t, certPEM), key: signer, certPEM: certPEM, keyPEM: keyPEM}
}

// newCSR returns a new key and a CSR for it with the given common name and
// URI SANs.
func newCSR(t *testing.T, commonName string, uris ...string) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.CertificateRequest{Subject: pkix.Name{CommonName: commonName}}
	for _, raw := range uris {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		tmpl.URIs = append(tmpl.URIs, u)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// tamperCSR flips a bit of the signature of a CSR.
func tamperCSR(t *testing.T, csrPEM []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(csrPEM)
	der := append([]byte(nil), block.Bytes...)
	der[len(der)-1] ^= 0x01
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// newLeaf signs a workload certificate with the SPIFFE ID uri.
func newLeaf(t *testing.T, issuer *x509.Certificate, issuerKey crypto.Signer, uri string) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		URIs:         []*url.URL{u},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, key.Public(), issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

func parseCert(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("not a PEM certificate: %q", certPEM)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

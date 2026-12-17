// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

func TestMTLSLinkCACommand_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &MTLSLinkCACommand{}
	var _ cli.Command = &MTLSLinkCACreateRootCommand{}
	var _ cli.Command = &MTLSLinkCASignCommand{}
}

func TestMTLSLinkCACommand_CreateRootAndSign(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	caDir := filepath.Join(dir, "link-ca")

	// create-root writes the certificate and the key, the key private.
	ui := cli.NewMockUi()
	code := (&MTLSLinkCACreateRootCommand{Meta: Meta{Ui: ui}}).Run([]string{"-out", caDir})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	certPath := filepath.Join(caDir, "link-root.pem")
	keyPath := filepath.Join(caDir, "link-root.key")
	rootPEM, err := os.ReadFile(certPath)
	must.NoError(t, err)
	keyPEM, err := os.ReadFile(keyPath)
	must.NoError(t, err)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(keyPath)
		must.NoError(t, err)
		must.Eq(t, os.FileMode(0o600), info.Mode().Perm())
	}
	fingerprint, err := linkca.RootFingerprint(rootPEM)
	must.NoError(t, err)
	must.StrContains(t, ui.OutputWriter.String(), fingerprint)
	must.StrContains(t, ui.OutputWriter.String(), keyPath)

	// A second create-root never replaces a root.
	ui = cli.NewMockUi()
	code = (&MTLSLinkCACreateRootCommand{Meta: Meta{Ui: ui}}).Run([]string{"-out", caDir})
	must.One(t, code)
	must.StrContains(t, ui.ErrorWriter.String(), "already exists")
	again, err := os.ReadFile(keyPath)
	must.NoError(t, err)
	must.Eq(t, string(keyPEM), string(again))

	// sign prints the intermediate for the CSR, constrained to the region.
	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	csrDER, err := x509.CreateCertificateRequest(rand.Reader,
		&x509.CertificateRequest{Subject: pkix.Name{CommonName: "us-east.link"}}, interKey)
	must.NoError(t, err)
	csrPath := filepath.Join(dir, "csr.pem")
	must.NoError(t, os.WriteFile(csrPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}), 0o600))

	ui = cli.NewMockUi()
	code = (&MTLSLinkCASignCommand{Meta: Meta{Ui: ui}}).Run([]string{
		"-root-cert", certPath, "-root-key", keyPath, "-region", "us-east", csrPath,
	})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	out := ui.OutputWriter.String()
	block, rest := pem.Decode([]byte(out))
	must.NotNil(t, block)
	must.Eq(t, "CERTIFICATE", block.Type)
	must.Eq(t, "", strings.TrimSpace(string(rest)))
	must.NoError(t, linkca.CheckIntermediate([]byte(out), rootPEM, "us-east", interKey.Public()))
}

func TestMTLSLinkCACommand_SignRefused(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	ui := cli.NewMockUi()
	must.Zero(t, (&MTLSLinkCACreateRootCommand{Meta: Meta{Ui: ui}}).Run([]string{"-out", dir}))
	certPath := filepath.Join(dir, "link-root.pem")
	keyPath := filepath.Join(dir, "link-root.key")

	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, interKey)
	must.NoError(t, err)
	csrPath := filepath.Join(dir, "csr.pem")
	must.NoError(t, os.WriteFile(csrPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}), 0o600))

	cases := []struct {
		name      string
		args      []string
		errSubstr string
	}{
		{name: "no region", args: []string{"-root-cert", certPath, "-root-key", keyPath, csrPath}, errSubstr: "-region"},
		{name: "no root cert", args: []string{"-root-key", keyPath, "-region", "us-east", csrPath}, errSubstr: "-root-cert"},
		{name: "no root key", args: []string{"-root-cert", certPath, "-region", "us-east", csrPath}, errSubstr: "-root-key"},
		{name: "no csr", args: []string{"-root-cert", certPath, "-root-key", keyPath, "-region", "us-east"}, errSubstr: "one argument"},
		{name: "region with a dot", args: []string{"-root-cert", certPath, "-root-key", keyPath, "-region", "eu.west", csrPath}, errSubstr: `"."`},
		{name: "missing csr file", args: []string{"-root-cert", certPath, "-root-key", keyPath, "-region", "us-east", filepath.Join(dir, "none.pem")}, errSubstr: "none.pem"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ui := cli.NewMockUi()
			code := (&MTLSLinkCASignCommand{Meta: Meta{Ui: ui}}).Run(tc.args)
			must.One(t, code)
			must.StrContains(t, ui.ErrorWriter.String(), tc.errSubstr)
			must.Eq(t, "", ui.OutputWriter.String())
		})
	}
}

func TestMTLSLinkCACommand_CreateRootNeedsOut(t *testing.T) {
	ci.Parallel(t)
	ui := cli.NewMockUi()
	code := (&MTLSLinkCACreateRootCommand{Meta: Meta{Ui: ui}}).Run(nil)
	must.One(t, code)
	must.StrContains(t, ui.ErrorWriter.String(), "-out")
}

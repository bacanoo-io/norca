// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func TestMTLSLinkCACommand_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &MTLSLinkCACommand{}
	var _ cli.Command = &MTLSLinkCACreateRootCommand{}
	var _ cli.Command = &MTLSLinkCASignCommand{}
	var _ cli.Command = &MTLSLinkCARequestCommand{}
	var _ cli.Command = &MTLSLinkCAInstallCommand{}
	var _ cli.Command = &MTLSLinkCAStatusCommand{}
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

// TestMTLSLinkCACommand_RequestInstallStatus runs the cluster side of the
// link CA against a test server: request prints the CSR, sign (offline)
// signs it, install installs the intermediate, status shows it, in text and
// in JSON; a refused install prints the check that refused it.
func TestMTLSLinkCACommand_RequestInstallStatus(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, false, nil)
	defer srv.Shutdown()
	// The keyring is ready once the workload CA exists.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			roots, _, err := client.MTLS().Roots(nil)
			return err == nil && roots.ActiveRootID != ""
		}),
		wait.Timeout(20*time.Second), wait.Gap(100*time.Millisecond)))
	dir := t.TempDir()

	run := func(cmd cli.Command, ui *cli.MockUi, args ...string) (int, string, string) {
		code := cmd.Run(append([]string{"-address=" + url}, args...))
		return code, ui.OutputWriter.String(), ui.ErrorWriter.String()
	}

	ui := cli.NewMockUi()
	code, out, errOut := run(&MTLSLinkCAStatusCommand{Meta: Meta{Ui: ui}}, ui)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "global.link")
	must.StrContains(t, out, "Installed")

	// request prints the CSR in PEM.
	ui = cli.NewMockUi()
	code, out, errOut = run(&MTLSLinkCARequestCommand{Meta: Meta{Ui: ui}}, ui)
	must.Zero(t, code, must.Sprint(errOut))
	block, rest := pem.Decode([]byte(out))
	must.NotNil(t, block)
	must.Eq(t, "CERTIFICATE REQUEST", block.Type)
	must.Eq(t, "", strings.TrimSpace(string(rest)))
	csrPath := filepath.Join(dir, "csr.pem")
	must.NoError(t, os.WriteFile(csrPath, []byte(out), 0o600))

	// The root and the intermediates, signed offline.
	caDir := filepath.Join(dir, "link-ca")
	ui = cli.NewMockUi()
	must.Zero(t, (&MTLSLinkCACreateRootCommand{Meta: Meta{Ui: ui}}).Run([]string{"-out", caDir}))
	rootPath := filepath.Join(caDir, "link-root.pem")
	keyPath := filepath.Join(caDir, "link-root.key")
	sign := func(region string) string {
		t.Helper()
		ui := cli.NewMockUi()
		code := (&MTLSLinkCASignCommand{Meta: Meta{Ui: ui}}).Run([]string{
			"-root-cert", rootPath, "-root-key", keyPath, "-region", region, csrPath,
		})
		must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
		path := filepath.Join(dir, region+".pem")
		must.NoError(t, os.WriteFile(path, ui.OutputWriter.Bytes(), 0o600))
		return path
	}

	// An intermediate for another region is refused, with the check.
	ui = cli.NewMockUi()
	code, _, errOut = run(&MTLSLinkCAInstallCommand{Meta: Meta{Ui: ui}}, ui, sign("other"), rootPath)
	must.One(t, code)
	must.StrContains(t, errOut, "name constraint")

	ui = cli.NewMockUi()
	code, out, errOut = run(&MTLSLinkCAInstallCommand{Meta: Meta{Ui: ui}}, ui, sign("global"), rootPath)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "Installed the link CA")

	rootPEM, err := os.ReadFile(rootPath)
	must.NoError(t, err)
	fingerprint, err := linkca.RootFingerprint(rootPEM)
	must.NoError(t, err)
	ui = cli.NewMockUi()
	code, out, errOut = run(&MTLSLinkCAStatusCommand{Meta: Meta{Ui: ui}}, ui)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, fingerprint)
	must.StrContains(t, out, "true")
	must.StrContains(t, out, "Not Before")
	must.StrContains(t, out, "Not After")

	ui = cli.NewMockUi()
	code, out, errOut = run(&MTLSLinkCAStatusCommand{Meta: Meta{Ui: ui}}, ui, "-json")
	must.Zero(t, code, must.Sprint(errOut))
	var status api.MTLSLinkCAStatus
	must.NoError(t, json.Unmarshal([]byte(out), &status))
	must.True(t, status.Installed)
	must.False(t, status.Pending)
	must.Eq(t, "global.link", status.TrustDomain)
	must.Eq(t, fingerprint, status.RootFingerprint)
	must.False(t, status.NotBefore.IsZero())
	must.True(t, status.NotBefore.Before(status.NotAfter))

	// -force keeps an intermediate whose key decrypts: no warning, and the
	// intermediate stays installed next to the new request.
	ui = cli.NewMockUi()
	code, out, errOut = run(&MTLSLinkCARequestCommand{Meta: Meta{Ui: ui}}, ui, "-force")
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "CERTIFICATE REQUEST")
	must.Eq(t, "", errOut)
	forced, err := client.MTLS().LinkCAStatus(nil)
	must.NoError(t, err)
	must.True(t, forced.Installed)
	must.True(t, forced.Pending)

	// Usage errors.
	ui = cli.NewMockUi()
	code, _, errOut = run(&MTLSLinkCAInstallCommand{Meta: Meta{Ui: ui}}, ui, rootPath)
	must.One(t, code)
	must.StrContains(t, errOut, "two arguments")
	ui = cli.NewMockUi()
	code, _, errOut = run(&MTLSLinkCARequestCommand{Meta: Meta{Ui: ui}}, ui, "extra")
	must.One(t, code)
	must.StrContains(t, errOut, "no arguments")
}

func TestMTLSLinkCACommand_CreateRootNeedsOut(t *testing.T) {
	ci.Parallel(t)
	ui := cli.NewMockUi()
	code := (&MTLSLinkCACreateRootCommand{Meta: Meta{Ui: ui}}).Run(nil)
	must.One(t, code)
	must.StrContains(t, ui.ErrorWriter.String(), "-out")
}

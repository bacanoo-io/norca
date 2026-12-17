// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

// testMTLSCert returns a self-signed CA certificate in PEM.
func testMTLSCert(t *testing.T, serial int64) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	must.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// TestMTLSRootsCommand_PEM checks that "norca mtls roots -pem" prints the
// certificates of every CA of the region, active, prepared and retired, in
// PEM one after another, and that the table names their states.
func TestMTLSRootsCommand_PEM(t *testing.T) {
	ci.Parallel(t)

	now := time.Now().UTC()
	roots := &api.MTLSRoots{
		TrustDomain:  "global.norca",
		ActiveRootID: "active-id",
		Roots: []*api.MTLSRoot{
			{ID: "retired-id", Region: "global", TrustDomain: "global.norca", RootCert: testMTLSCert(t, 1),
				RotatedOutAt: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)},
			{ID: "active-id", Region: "global", TrustDomain: "global.norca", RootCert: testMTLSCert(t, 2),
				Active: true, NotAfter: now.Add(time.Hour)},
			{ID: "prepared-id", Region: "global", TrustDomain: "global.norca", RootCert: testMTLSCert(t, 3),
				PreparedAt: now, NotAfter: now.Add(2 * time.Hour)},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/mtls/roots" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(roots)
	}))
	t.Cleanup(srv.Close)
	run := func(args ...string) (int, string, string) {
		ui := cli.NewMockUi()
		code := (&MTLSRootsCommand{Meta: Meta{Ui: ui}}).Run(append([]string{"-address=" + srv.URL}, args...))
		return code, ui.OutputWriter.String(), ui.ErrorWriter.String()
	}

	code, out, errOut := run("-pem")
	must.Zero(t, code, must.Sprint(errOut))
	var certs []*x509.Certificate
	rest := []byte(out)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		must.NoError(t, err)
		certs = append(certs, cert)
	}
	must.Len(t, 3, certs)
	for i, cert := range certs {
		must.Eq(t, int64(i+1), cert.SerialNumber.Int64())
	}
	must.Eq(t, "", strings.TrimSpace(string(rest)))

	code, out, errOut = run()
	must.Zero(t, code, must.Sprint(errOut))
	for _, want := range []string{"active-id", "prepared-id", "retired-id", "active", "prepared", "retired"} {
		must.StrContains(t, out, want)
	}

	code, out, errOut = run("-json")
	must.Zero(t, code, must.Sprint(errOut))
	var decoded api.MTLSRoots
	must.NoError(t, json.Unmarshal([]byte(out), &decoded))
	must.Len(t, 3, decoded.Roots)
	must.True(t, decoded.Roots[2].IsPrepared())

	code, _, errOut = run("-pem", "-json")
	must.One(t, code)
	must.StrContains(t, errOut, "Only one of -pem and -json")
}

// TestMTLSCACommands checks that prepare, activate (with and without
// -root-id) and rotate call their endpoints and print the root ID, and that
// an error of the API is shown.
func TestMTLSCACommands(t *testing.T) {
	ci.Parallel(t)

	var (
		lock  sync.Mutex
		calls []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		lock.Unlock()
		var id string
		switch r.URL.Path {
		case "/v1/mtls/ca/prepare":
			id = "prepared-id"
		case "/v1/mtls/ca/activate":
			switch r.URL.Query().Get("root_id") {
			case "", "prepared-id":
				id = "prepared-id"
			default:
				http.Error(w, "the prepared certificate authority is prepared-id, not "+r.URL.Query().Get("root_id"), http.StatusConflict)
				return
			}
		case "/v1/mtls/ca/rotate":
			id = "rotated-id"
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"RootID": id})
	}))
	t.Cleanup(srv.Close)
	run := func(cmd cli.Command, ui *cli.MockUi, args ...string) (int, string, string) {
		code := cmd.Run(append([]string{"-address=" + srv.URL}, args...))
		return code, ui.OutputWriter.String(), ui.ErrorWriter.String()
	}

	ui := cli.NewMockUi()
	code, out, errOut := run(&MTLSCAPrepareCommand{Meta: Meta{Ui: ui}}, ui)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "prepared-id")

	ui = cli.NewMockUi()
	code, out, errOut = run(&MTLSCAActivateCommand{Meta: Meta{Ui: ui}}, ui)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "Activated certificate authority prepared-id")

	ui = cli.NewMockUi()
	code, out, errOut = run(&MTLSCAActivateCommand{Meta: Meta{Ui: ui}}, ui, "-root-id=prepared-id")
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "prepared-id")

	ui = cli.NewMockUi()
	code, _, errOut = run(&MTLSCAActivateCommand{Meta: Meta{Ui: ui}}, ui, "-root-id=other-id")
	must.One(t, code)
	must.StrContains(t, errOut, "the prepared certificate authority is prepared-id, not other-id")

	ui = cli.NewMockUi()
	code, out, errOut = run(&MTLSCARotateCommand{Meta: Meta{Ui: ui}}, ui)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "rotated-id")

	lock.Lock()
	defer lock.Unlock()
	must.Eq(t, []string{
		"PUT /v1/mtls/ca/prepare",
		"PUT /v1/mtls/ca/activate",
		"PUT /v1/mtls/ca/activate?root_id=prepared-id",
		"PUT /v1/mtls/ca/activate?root_id=other-id",
		"PUT /v1/mtls/ca/rotate",
	}, calls)
}

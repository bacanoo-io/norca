// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func TestHTTP_ServiceMTLSConversion(t *testing.T) {
	ci.Parallel(t)

	must.Nil(t, apiServiceMTLSToStructs(nil))
	must.Eq(t, &structs.ServiceMTLS{
		Mode: structs.MTLSModeApp, ChangeMode: structs.MTLSChangeModeSignal, ChangeSignal: "SIGHUP", ChangeOn: structs.MTLSChangeOnBundle,
	}, apiServiceMTLSToStructs(&api.ServiceMTLS{
		Mode: api.MTLSModeApp, ChangeMode: api.MTLSChangeModeSignal, ChangeSignal: "SIGHUP", ChangeOn: api.MTLSChangeOnBundle,
	}))
	must.Eq(t, &structs.ServiceMTLS{Mode: structs.MTLSModeApp, EnvoyRBAC: true},
		apiServiceMTLSToStructs(&api.ServiceMTLS{Mode: api.MTLSModeApp, EnvoyRBAC: true}))
	must.Eq(t, &structs.ServiceMTLS{Mode: structs.MTLSModeApp, Link: true},
		apiServiceMTLSToStructs(&api.ServiceMTLS{Mode: api.MTLSModeApp, Link: true}))
	got := apiServiceMTLSToStructs(&api.ServiceMTLS{
		Mode: api.MTLSModeSidecar,
		Upstreams: []*api.ServiceMTLSUpstream{
			nil,
			{Name: "db", Service: "postgres", LocalPort: 5432},
			{Name: "cache", Service: "redis", Namespace: "cache", LocalPort: 6379},
		},
	})
	must.Eq(t, &structs.ServiceMTLS{
		Mode: structs.MTLSModeSidecar,
		Upstreams: []*structs.ServiceMTLSUpstream{
			{Name: "db", Service: "postgres", LocalPort: 5432},
			{Name: "cache", Service: "redis", Namespace: "cache", LocalPort: 6379},
		},
	}, got)
}

// TestHTTP_MTLSPrepareActivate checks the CA endpoints over HTTP: prepare
// returns the prepared CA (the same one when called again), the roots list
// it with PreparedAt and not active, activate answers 409 for another
// root_id and 400 without a prepared CA, and rotate stays one step.
func TestHTTP_MTLSPrepareActivate(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		m := s.Client().MTLS()
		var first *api.MTLSRoots
		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool {
				roots, _, err := m.Roots(nil)
				first = roots
				return err == nil && roots.ActiveRootID != ""
			}),
			wait.Timeout(20*time.Second), wait.Gap(100*time.Millisecond)))

		prepared, err := m.PrepareCA(nil)
		must.NoError(t, err)
		must.NotEq(t, "", prepared.RootID)
		must.NotEq(t, first.ActiveRootID, prepared.RootID)
		again, err := m.PrepareCA(nil)
		must.NoError(t, err)
		must.Eq(t, prepared.RootID, again.RootID)

		roots, _, err := m.Roots(nil)
		must.NoError(t, err)
		must.Eq(t, first.ActiveRootID, roots.ActiveRootID)
		must.Len(t, 2, roots.Roots)
		for _, root := range roots.Roots {
			if root.ID == prepared.RootID {
				must.True(t, root.IsPrepared())
				must.False(t, root.Active)
				must.False(t, root.PreparedAt.IsZero())
				must.True(t, root.RotatedOutAt.IsZero())
			}
		}

		statusOf := func(err error) int {
			var respErr api.UnexpectedResponseError
			must.True(t, errors.As(err, &respErr), must.Sprint(err))
			return respErr.StatusCode()
		}
		_, err = m.ActivateCA(first.ActiveRootID, nil)
		must.Eq(t, http.StatusConflict, statusOf(err))
		must.ErrorContains(t, err, "the prepared certificate authority is "+prepared.RootID+", not "+first.ActiveRootID)

		activated, err := m.ActivateCA(prepared.RootID, nil)
		must.NoError(t, err)
		must.Eq(t, prepared.RootID, activated.RootID)

		_, err = m.ActivateCA("", nil)
		must.Eq(t, http.StatusBadRequest, statusOf(err))
		must.ErrorContains(t, err, "no prepared certificate authority")

		rotated, err := m.RotateCA(nil)
		must.NoError(t, err)
		roots, _, err = m.Roots(nil)
		must.NoError(t, err)
		must.Eq(t, rotated.RootID, roots.ActiveRootID)
	})
}

// TestHTTP_MTLSLinkCA checks the link CA endpoints over HTTP: the status of
// a region without a link CA, a request that returns the CSR, an install of
// the intermediate signed for it (a refused one answers 400 with the check),
// the status after it, and the methods each path takes.
func TestHTTP_MTLSLinkCA(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		m := s.Client().MTLS()
		// The keyring is ready once the workload CA exists.
		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool {
				roots, _, err := m.Roots(nil)
				return err == nil && roots.ActiveRootID != ""
			}),
			wait.Timeout(20*time.Second), wait.Gap(100*time.Millisecond)))

		status, err := m.LinkCAStatus(nil)
		must.NoError(t, err)
		must.Eq(t, api.MTLSLinkCAStatus{TrustDomain: "global.link"}, *status)

		csrPEM, err := m.LinkCARequest(nil)
		must.NoError(t, err)
		block, _ := pem.Decode([]byte(csrPEM))
		must.NotNil(t, block)
		must.Eq(t, "CERTIFICATE REQUEST", block.Type)
		status, err = m.LinkCAStatus(nil)
		must.NoError(t, err)
		must.True(t, status.Pending)
		must.False(t, status.Installed)

		now := time.Now()
		rootPEM, rootKey, err := linkca.CreateRoot(now)
		must.NoError(t, err)
		wrongRegion, err := linkca.SignIntermediate([]byte(csrPEM), rootPEM, rootKey, "other", now)
		must.NoError(t, err)
		err = m.LinkCAInstall(string(wrongRegion), string(rootPEM), nil)
		var respErr api.UnexpectedResponseError
		must.True(t, errors.As(err, &respErr), must.Sprint(err))
		must.Eq(t, http.StatusBadRequest, respErr.StatusCode())
		must.ErrorContains(t, err, "name constraint")

		intermediate, err := linkca.SignIntermediate([]byte(csrPEM), rootPEM, rootKey, "global", now)
		must.NoError(t, err)
		must.NoError(t, m.LinkCAInstall(string(intermediate), string(rootPEM), nil))
		// The deployer installs again on every pass.
		must.NoError(t, m.LinkCAInstall(string(intermediate), string(rootPEM), nil))

		fingerprint, err := linkca.RootFingerprint(rootPEM)
		must.NoError(t, err)
		status, err = m.LinkCAStatus(nil)
		must.NoError(t, err)
		must.True(t, status.Installed)
		must.False(t, status.Pending)
		must.Eq(t, "global.link", status.TrustDomain)
		must.Eq(t, fingerprint, status.RootFingerprint)
		must.False(t, status.NotAfter.IsZero())
		certBlock, _ := pem.Decode(intermediate)
		must.NotNil(t, certBlock)
		cert, err := x509.ParseCertificate(certBlock.Bytes)
		must.NoError(t, err)
		must.True(t, cert.NotBefore.Equal(status.NotBefore), must.Sprintf("%s != %s", cert.NotBefore, status.NotBefore))

		// ?force=true keeps an intermediate whose key decrypts; a force that
		// is not a bool is refused.
		forced, err := m.LinkCARequestOpts(&api.LinkCARequestOptions{Force: true}, nil)
		must.NoError(t, err)
		must.False(t, forced.DroppedIntermediate)
		must.StrContains(t, forced.CSR, "CERTIFICATE REQUEST")
		status, err = m.LinkCAStatus(nil)
		must.NoError(t, err)
		must.True(t, status.Installed)
		badReq, err := http.NewRequest(http.MethodPut, "/v1/mtls/link-ca/request?force=maybe", nil)
		must.NoError(t, err)
		badResp := httptest.NewRecorder()
		_, err = s.Server.MTLSLinkCARequestRequest(badResp, badReq)
		var coded HTTPCodedError
		must.True(t, errors.As(err, &coded), must.Sprint(err))
		must.Eq(t, http.StatusBadRequest, coded.Code())

		// A link root rotation: the next root is trusted, an intermediate of
		// it switches the region, the previous root is removed; the status
		// names each root.
		nextPEM, nextKey, err := linkca.CreateRoot(now)
		must.NoError(t, err)
		nextFingerprint, err := linkca.RootFingerprint(nextPEM)
		must.NoError(t, err)
		must.NoError(t, m.LinkCATrust(&api.LinkCATrustRequest{NextRootPEM: string(nextPEM)}, nil))
		status, err = m.LinkCAStatus(nil)
		must.NoError(t, err)
		must.Eq(t, fingerprint, status.RootFingerprint)
		must.Eq(t, nextFingerprint, status.NextRootFingerprint)
		err = m.LinkCATrust(&api.LinkCATrustRequest{}, nil)
		must.True(t, errors.As(err, &respErr), must.Sprint(err))
		must.Eq(t, http.StatusBadRequest, respErr.StatusCode())

		csrPEM, err = m.LinkCARequest(nil)
		must.NoError(t, err)
		switched, err := linkca.SignIntermediate([]byte(csrPEM), nextPEM, nextKey, "global", now)
		must.NoError(t, err)
		must.NoError(t, m.LinkCAInstall(string(switched), string(nextPEM), nil))
		status, err = m.LinkCAStatus(nil)
		must.NoError(t, err)
		must.Eq(t, nextFingerprint, status.RootFingerprint)
		must.Eq(t, fingerprint, status.PreviousRootFingerprint)
		must.Eq(t, "", status.NextRootFingerprint)
		must.NoError(t, m.LinkCATrust(&api.LinkCATrustRequest{RemovePrevious: true}, nil))

		// The one-step rotation: an intermediate of an unknown root is
		// refused (409) unless the root is replaced.
		csrPEM, err = m.LinkCARequest(nil)
		must.NoError(t, err)
		replacement, err := linkca.SignIntermediate([]byte(csrPEM), rootPEM, rootKey, "global", now)
		must.NoError(t, err)
		err = m.LinkCAInstall(string(replacement), string(rootPEM), nil)
		must.True(t, errors.As(err, &respErr), must.Sprint(err))
		must.Eq(t, http.StatusConflict, respErr.StatusCode())
		must.NoError(t, m.LinkCAInstallOpts(string(replacement), string(rootPEM),
			&api.LinkCAInstallOptions{ReplaceRoot: true}, nil))
		status, err = m.LinkCAStatus(nil)
		must.NoError(t, err)
		must.Eq(t, fingerprint, status.RootFingerprint)
		must.Eq(t, "", status.PreviousRootFingerprint)

		for _, c := range []struct{ method, path string }{
			{http.MethodGet, "/v1/mtls/link-ca/request"},
			{http.MethodGet, "/v1/mtls/link-ca"},
			{http.MethodPut, "/v1/mtls/link-ca/status"},
			{http.MethodGet, "/v1/mtls/link-ca/trust"},
		} {
			req, err := http.NewRequest(c.method, c.path, nil)
			must.NoError(t, err)
			respW := httptest.NewRecorder()
			s.Server.mux.ServeHTTP(respW, req)
			must.Eq(t, http.StatusMethodNotAllowed, respW.Code, must.Sprintf("%s %s", c.method, c.path))
		}
	})
}

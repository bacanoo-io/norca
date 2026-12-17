// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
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

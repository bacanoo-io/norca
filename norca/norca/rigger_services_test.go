// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger/host"
)

// The service inspector of the server's engines: the services and the
// lookups of a job from its specification, and the owners of a service name
// from the catalog and the releases, each owner mapped to the release whose
// current revision holds its job or to none; read with the caller's token.
func TestRiggerServiceInspector(t *testing.T) {
	ci.Parallel(t)

	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	_, err := c.apply("default", "cache", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "cache", Version: "1.0.0"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("cache-job")}},
	})
	must.NoError(t, err)

	regs := mock.ServiceRegistrations()
	regs[0].ServiceName, regs[0].JobID = "redis", "cache-job"
	regs[1].ServiceName, regs[1].JobID, regs[1].Namespace = "redis", "loose", "default"
	must.NoError(t, c.srv.State().UpsertServiceRegistrations(structs.MsgTypeTestSetup, 5000, regs))

	h := &riggerHosts{srv: c.srv, token: c.token, namespace: structs.DefaultNamespace}
	insp := riggerServiceInspector(h)

	t.Run("job services", func(t *testing.T) {
		spec := `{
		  "ID": "web", "Datacenters": ["dc1"],
		  "TaskGroups": [{
		    "Name": "g",
		    "Services": [{"Name": "web", "Checks": [{"Type": "http"}]}],
		    "Tasks": [{
		      "Name": "t",
		      "ServiceLookups": [{"Label": "db", "Service": "redis", "Datacenters": ["dc1"]}]
		    }]
		  }]
		}`

		js, err := insp.JobServices(t.Context(), host.Job{ID: "web", Spec: json.RawMessage(spec)})
		must.NoError(t, err)
		must.Eq(t, []string{"dc1"}, js.Datacenters)
		must.Len(t, 1, js.Groups)
		must.Eq(t, []host.ServiceDecl{{Name: "web", Provider: "nomad", HasChecks: true}}, js.Groups[0].Services)
		must.Len(t, 1, js.Lookups)
		must.Eq(t, "t", js.Lookups[0].Task)
		must.Eq(t, "redis", js.Lookups[0].Service)
		must.Eq(t, []string{"dc1"}, js.Lookups[0].Datacenters)
	})

	t.Run("owners", func(t *testing.T) {
		owners, err := insp.ServiceOwners(t.Context(), "default", "redis")
		must.NoError(t, err)
		must.Len(t, 2, owners)
		must.Eq(t, "cache-job", owners[0].JobID)
		must.NotNil(t, owners[0].Release)
		must.Eq(t, host.ReleaseRef{Namespace: "default", Name: "cache"}, *owners[0].Release)
		must.Eq(t, "loose", owners[1].JobID)
		must.Nil(t, owners[1].Release)

		none, err := insp.ServiceOwners(t.Context(), "default", "unknown")
		must.NoError(t, err)
		must.SliceEmpty(t, none)
	})

	t.Run("token refused", func(t *testing.T) {
		weak := mock.CreatePolicyAndToken(t, c.srv.State(), 5100, "secrets-only",
			`namespace "default" { variables { path "*" { capabilities = ["read"] } } }`)
		weakInsp := riggerServiceInspector(&riggerHosts{srv: c.srv, token: weak.SecretID, namespace: structs.DefaultNamespace})

		_, err := weakInsp.ServiceOwners(t.Context(), "default", "redis")
		must.ErrorContains(t, err, "Permission denied")
	})
}

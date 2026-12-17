// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec_test

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/jobspec"
	"github.com/bacanoo-io/norca/norca/jobspec2"
	"github.com/shoenig/test/must"
)

const serviceMTLSJob = `
job "mtls" {
  group "group" {
    service {
      name     = "api"
      port     = "http"
      provider = "nomad"

      mtls {
        mode = "sidecar"

        upstream "db" {
          service    = "postgres"
          local_port = 5432
        }

        upstream "cache" {
          service    = "redis"
          namespace  = "cache"
          local_port = 6379
        }
      }
    }

    service {
      name     = "admin"
      provider = "nomad"

      mtls {}
    }

    service {
      name     = "openobserve"
      provider = "nomad"

      mtls {
        change_mode = "restart"
      }
    }

    service {
      name     = "import"
      port     = "imports"
      provider = "nomad"

      mtls {
        mode       = "app"
        envoy_rbac = true
      }
    }

    service {
      name     = "link"
      port     = "link"
      provider = "nomad"

      mtls {
        link = true
      }
    }

    task "app" {
      driver = "docker"

      service {
        name     = "reloader"
        provider = "nomad"

        mtls {
          mode          = "app"
          change_mode   = "signal"
          change_signal = "SIGHUP"
          change_on     = "certificate"
        }
      }
    }
  }
}
`

func TestParse_ServiceMTLS(t *testing.T) {
	ci.Parallel(t)

	check := func(t *testing.T, job *api.Job) {
		m := job.TaskGroups[0].Services[0].MTLS
		must.NotNil(t, m)
		must.Eq(t, "sidecar", m.Mode)
		must.Len(t, 2, m.Upstreams)
		must.Eq(t, &api.ServiceMTLSUpstream{Name: "db", Service: "postgres", LocalPort: 5432}, m.Upstreams[0])
		must.Eq(t, &api.ServiceMTLSUpstream{
			Name: "cache", Service: "redis", Namespace: "cache", LocalPort: 6379}, m.Upstreams[1])

		empty := job.TaskGroups[0].Services[1].MTLS
		must.NotNil(t, empty)
		empty.Canonicalize()
		must.Eq(t, api.MTLSModeApp, empty.Mode)

		must.Eq(t, &api.ServiceMTLS{ChangeMode: api.MTLSChangeModeRestart}, job.TaskGroups[0].Services[2].MTLS)
		must.Eq(t, &api.ServiceMTLS{Mode: api.MTLSModeApp, EnvoyRBAC: true}, job.TaskGroups[0].Services[3].MTLS)
		must.Eq(t, &api.ServiceMTLS{Link: true}, job.TaskGroups[0].Services[4].MTLS)
		must.Eq(t, &api.ServiceMTLS{
			Mode: api.MTLSModeApp, ChangeMode: api.MTLSChangeModeSignal, ChangeSignal: "SIGHUP", ChangeOn: api.MTLSChangeOnCertificate,
		}, job.TaskGroups[0].Tasks[0].Services[0].MTLS)
	}

	t.Run("hcl2", func(t *testing.T) {
		job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
			Path: "input.hcl",
			Body: []byte(serviceMTLSJob),
		})
		must.NoError(t, err)
		check(t, job)
	})

	t.Run("hcl1", func(t *testing.T) {
		job, err := jobspec.Parse(strings.NewReader(serviceMTLSJob))
		must.NoError(t, err)
		check(t, job)
	})

	t.Run("hcl1 invalid key", func(t *testing.T) {
		_, err := jobspec.Parse(strings.NewReader(strings.Replace(serviceMTLSJob, "local_port = 5432", "local_prt = 5432", 1)))
		must.ErrorContains(t, err, "local_prt")

		_, err = jobspec.Parse(strings.NewReader(strings.Replace(serviceMTLSJob, "change_on ", "change_at ", 1)))
		must.ErrorContains(t, err, "change_at")
	})

	t.Run("hcl2 invalid key", func(t *testing.T) {
		_, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
			Path: "input.hcl",
			Body: []byte(strings.Replace(serviceMTLSJob, "local_port = 5432", "local_prt = 5432", 1)),
		})
		must.ErrorContains(t, err, `An argument named "local_prt" is not expected here`)
	})
}

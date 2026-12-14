// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/jobspec"
	"github.com/bacanoo-io/norca/norca/jobspec2"
	"github.com/shoenig/test/must"
)

const serviceDiscoveryJob = `
job "discovery" {
  group "group" {
    service {
      name     = "api"
      port     = "http"
      provider = "nomad"

      discovery {
        prefer            = "datacenter"
        min_local         = 2
        overflow_fraction = 0.3
        include_not_ready = true
      }

      check {
        type                     = "http"
        path                     = "/health"
        interval                 = "5s"
        timeout                  = "2s"
        success_before_passing   = 2
        failures_before_critical = 3
      }
    }
  }
}
`

func TestParse_ServiceDiscovery(t *testing.T) {
	ci.Parallel(t)

	check := func(t *testing.T, job *api.Job) {
		service := job.TaskGroups[0].Services[0]
		d := service.Discovery
		must.NotNil(t, d)
		must.Eq(t, "datacenter", d.Prefer)
		must.Eq(t, 2, d.MinLocal)
		must.Eq(t, 0.3, *d.OverflowFraction)
		must.True(t, d.IncludeNotReady)
		must.Eq(t, 2, service.Checks[0].SuccessBeforePassing)
		must.Eq(t, 3, service.Checks[0].FailuresBeforeCritical)
	}

	t.Run("hcl2", func(t *testing.T) {
		job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
			Path: "input.hcl",
			Body: []byte(serviceDiscoveryJob),
		})
		must.NoError(t, err)
		check(t, job)
	})

	t.Run("hcl1", func(t *testing.T) {
		job, err := jobspec.Parse(strings.NewReader(serviceDiscoveryJob))
		must.NoError(t, err)
		check(t, job)
	})

	t.Run("hcl1 invalid key", func(t *testing.T) {
		_, err := jobspec.Parse(strings.NewReader(strings.Replace(serviceDiscoveryJob, "min_local", "min_locals", 1)))
		must.ErrorContains(t, err, "min_locals")
	})

	t.Run("hcl2 invalid key", func(t *testing.T) {
		_, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
			Path: "input.hcl",
			Body: []byte(strings.Replace(serviceDiscoveryJob, "min_local", "min_locals", 1)),
		})
		must.ErrorContains(t, err, `An argument named "min_locals" is not expected here`)
	})
}

// TestJobspec_FailoverRegionsRefused checks that a job naming another region
// for service discovery or workload mTLS fails to parse, with a message that
// names the field and says discovery and mTLS are region-local: the failover
// regions of a discovery block, and the region and gateway of an mtls
// upstream.
func TestJobspec_FailoverRegionsRefused(t *testing.T) {
	ci.Parallel(t)

	const upstreamJob = `
job "mtls" {
  group "group" {
    service {
      name     = "api"
      port     = "http"
      provider = "nomad"

      mtls {
        mode = "sidecar"

        upstream "cache" {
          service    = "redis"
          %s
          local_port = 6379
        }
      }
    }
  }
}
`
	cases := []struct {
		name string
		job  string
		want error
	}{
		{
			name: "discovery failover",
			job: strings.Replace(serviceDiscoveryJob, "min_local         = 2",
				`min_local = 2
        failover  = ["eu-gcp", "us-hetzner"]`, 1),
			want: api.ErrDiscoveryFailover,
		},
		{
			name: "upstream region",
			job:  fmt.Sprintf(upstreamJob, `region = "eu"`),
			want: api.ErrMTLSUpstreamRegion,
		},
		{
			name: "upstream gateway",
			job:  fmt.Sprintf(upstreamJob, `gateway = "edge"`),
			want: api.ErrMTLSUpstreamGateway,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+" hcl2", func(t *testing.T) {
			_, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "input.hcl", Body: []byte(tc.job)})
			must.ErrorContains(t, err, "Unsupported argument; "+tc.want.Error())
		})
		t.Run(tc.name+" hcl1", func(t *testing.T) {
			_, err := jobspec.Parse(strings.NewReader(tc.job))
			must.ErrorContains(t, err, tc.want.Error())
		})
	}
}

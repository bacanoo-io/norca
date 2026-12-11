// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec2

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

func TestParse_GroupMetrics(t *testing.T) {
	t.Parallel()

	hcl := `
job "a" {
  group "api" {
    network {
      mode = "bridge"
      port "http" {
        to = 8080
      }
    }

    metrics {
      port     = "http"
      path     = "/metrics"
      format   = "prometheus"
      interval = "10s"
      include  = ["http_requests_in_flight", "checkout_queue"]
    }

    task "t" {
      driver = "raw_exec"
    }
  }

  group "plain" {
    task "t" {
      driver = "raw_exec"
    }
  }
}
`
	job, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Body: []byte(hcl)})
	must.NoError(t, err)

	m := job.TaskGroups[0].Metrics
	must.NotNil(t, m)
	must.Eq(t, "http", m.Port)
	must.Eq(t, "/metrics", *m.Path)
	must.Eq(t, "prometheus", *m.Format)
	must.Eq(t, 10*time.Second, *m.Interval)
	must.Eq(t, []string{"http_requests_in_flight", "checkout_queue"}, m.Include)

	must.Nil(t, job.TaskGroups[1].Metrics)
}

func TestParse_GroupMetrics_Minimal(t *testing.T) {
	t.Parallel()

	hcl := `
job "a" {
  group "api" {
    metrics {
      port    = "http"
      include = ["q"]
    }

    task "t" {
      driver = "raw_exec"
    }
  }
}
`
	job, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Body: []byte(hcl)})
	must.NoError(t, err)

	m := job.TaskGroups[0].Metrics
	must.NotNil(t, m)
	must.Nil(t, m.Interval)
}

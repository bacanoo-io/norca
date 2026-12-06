// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec2

import (
	"github.com/bacanoo-io/norca/norca/api"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

func TestDecodeJob_ServiceLookup(t *testing.T) {
	t.Parallel()

	hcl := `
job "web" {
  group "api" {
    task "server" {
      driver = "docker"

      service_lookup "sentinels" {
        service     = "cache-sentinel"
        datacenters = ["dc-1"]
        min         = 3
        timeout     = "5m"
      }

      service_lookup "db" {
        service = "postgres"
      }
    }
  }
}
`
	out, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Body: []byte(hcl), AllowFS: true})
	must.NoError(t, err)

	lookups := out.TaskGroups[0].Tasks[0].ServiceLookups
	must.Len(t, 2, lookups)

	sentinels := lookups[0]
	must.Eq(t, "sentinels", sentinels.Label)
	must.Eq(t, "cache-sentinel", sentinels.Service)
	must.Eq(t, []string{"dc-1"}, sentinels.Datacenters)
	must.NotNil(t, sentinels.Min)
	must.Eq(t, 3, *sentinels.Min)
	must.NotNil(t, sentinels.Timeout)
	must.Eq(t, 5*time.Minute, *sentinels.Timeout)

	db := lookups[1]
	must.Eq(t, "db", db.Label)
	must.Eq(t, "postgres", db.Service)
	must.Nil(t, db.Min)
	db.Canonicalize()
	must.Eq(t, 1, *db.Min)
	must.Eq(t, 5*time.Minute, *db.Timeout)
	must.True(t, *db.Port)
	must.Eq(t, ",", *db.Separator)
}

func parseServiceJob(t *testing.T, env string) (*api.Job, error) {
	t.Helper()
	hcl := `
job "web" {
  group "api" {
    task "server" {
      driver = "docker"
` + env + `
    }
  }
}
`
	return ParseWithConfig(&ParseConfig{Path: "input.hcl", Body: []byte(hcl), AllowFS: true})
}

func TestDecodeJob_ServiceAddressesFunction(t *testing.T) {
	t.Parallel()

	out, err := parseServiceJob(t, `
      env {
        A = service_addresses("cache-sentinel", { min = 3, datacenters = ["dc-1"], timeout = "1m", exclude_self = true, port = false, separator = ";", scheme = "redis://", tag = "primary", namespace = "ns" })
        B = service_address("db")
        C = "redis://${service_address("db")}/0"
      }
`)
	must.NoError(t, err)
	task := out.TaskGroups[0].Tasks[0]
	must.Len(t, 2, task.ServiceLookups)

	var sent, db *api.ServiceLookup
	for _, l := range task.ServiceLookups {
		switch l.Service {
		case "cache-sentinel":
			sent = l
		case "db":
			db = l
		}
	}
	must.NotNil(t, sent)
	must.NotNil(t, db)
	must.Eq(t, 3, *sent.Min)
	must.Eq(t, []string{"dc-1"}, sent.Datacenters)
	must.Eq(t, time.Minute, *sent.Timeout)
	must.True(t, sent.ExcludeSelf)
	must.False(t, *sent.Port)
	must.Eq(t, ";", *sent.Separator)
	must.Eq(t, "redis://", sent.Scheme)
	must.Eq(t, "primary", sent.Tag)
	must.Eq(t, "ns", sent.Namespace)

	must.Eq(t, "${service."+sent.Label+".addresses}", task.Env["A"])
	must.Eq(t, "${service."+db.Label+".address}", task.Env["B"])
	must.Eq(t, "redis://${service."+db.Label+".address}/0", task.Env["C"])
}

func TestDecodeJob_ServiceAddressesInConfig(t *testing.T) {
	t.Parallel()

	out, err := parseServiceJob(t, `
      config {
        args = ["--peers", service_addresses("x"), "--n", "1"]
        nested { v = service_address("y") }
      }
`)
	must.NoError(t, err)
	task := out.TaskGroups[0].Tasks[0]
	must.Len(t, 2, task.ServiceLookups)
	args := task.Config["args"].([]interface{})
	must.Eq[any](t, "${service."+task.ServiceLookups[0].Label+".addresses}", args[1])
}

func TestDecodeJob_ServiceAddressesErrors(t *testing.T) {
	t.Parallel()

	_, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", AllowFS: true, Body: []byte(`
job "web" {
  group "api" {
    service {
      name = "x"
      tags = [service_addresses("cache")]
    }
    task "server" { driver = "docker" }
  }
}
`)})
	must.Error(t, err)
	must.StrContains(t, err.Error(), "service_addresses() can be used only in a task's env, args and config: found in")
	must.StrContains(t, err.Error(), "Tags")

	// The error names the function that was used.
	_, err = ParseWithConfig(&ParseConfig{Path: "input.hcl", AllowFS: true, Body: []byte(`
job "web" {
  group "api" {
    meta {
      peer = service_address("cache")
    }
    task "server" { driver = "docker" }
  }
}
`)})
	must.Error(t, err)
	must.StrContains(t, err.Error(), "service_address() can be used only in a task's env, args and config: found in")
	must.StrContains(t, err.Error(), "Meta")

	_, err = parseServiceJob(t, `env { A = service_addresses("x", { min = "three" }) }`)
	must.Error(t, err)
	must.StrContains(t, err.Error(), "min")

	_, err = parseServiceJob(t, `env { A = service_addresses("x", { bogus = 1 }) }`)
	must.Error(t, err)
	must.StrContains(t, err.Error(), "bogus")
}

func TestDecodeJob_RunrefPlaceholderUntouched(t *testing.T) {
	t.Parallel()

	v := "\uE000abc\uE001"
	out, err := parseServiceJob(t, `env { A = "`+v+`" }`)
	must.NoError(t, err)
	must.Eq(t, v, out.TaskGroups[0].Tasks[0].Env["A"])
	must.Len(t, 0, out.TaskGroups[0].Tasks[0].ServiceLookups)
}

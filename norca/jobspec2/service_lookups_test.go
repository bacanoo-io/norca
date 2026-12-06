// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec2

import (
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

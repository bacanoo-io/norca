// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec2

import (
	"testing"

	"github.com/shoenig/test/must"
)

// TestParse_Gate checks the gate block of a job, and that a gate without
// approval parses as false.
func TestParse_Gate(t *testing.T) {
	t.Parallel()

	parse := func(gate string) (*bool, error) {
		src := `
job "web" {
  datacenters = ["dc1"]
` + gate + `
  group "web" {
    task "web" {
      driver = "docker"
    }
  }
}
`
		job, err := ParseWithConfig(&ParseConfig{Path: "web.hcl", Body: []byte(src), AllowFS: false})
		if err != nil {
			return nil, err
		}
		if job.Gate == nil {
			return nil, nil
		}
		job.Canonicalize()
		return job.Gate.Approval, nil
	}

	approval, err := parse("gate {\n approval = true\n}")
	must.NoError(t, err)
	must.NotNil(t, approval)
	must.True(t, *approval)

	approval, err = parse("gate {}")
	must.NoError(t, err)
	must.NotNil(t, approval)
	must.False(t, *approval)

	approval, err = parse("")
	must.NoError(t, err)
	must.Nil(t, approval)

	_, err = parse("gate {\n approval = true\n other = 1\n}")
	must.Error(t, err)
}

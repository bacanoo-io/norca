// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec

import (
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// TestParse_Gate checks the gate block of a job in the first job file
// syntax.
func TestParse_Gate(t *testing.T) {
	t.Parallel()

	parse := func(gate string) (*bool, bool, error) {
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
		job, err := Parse(strings.NewReader(src))
		if err != nil {
			return nil, false, err
		}
		if job.Gate == nil {
			return nil, false, nil
		}
		return job.Gate.Approval, true, nil
	}

	approval, ok, err := parse("gate {\n approval = true\n}")
	must.NoError(t, err)
	must.True(t, ok)
	must.True(t, *approval)

	_, ok, err = parse("")
	must.NoError(t, err)
	must.False(t, ok)

	_, _, err = parse("gate {\n approval = true\n other = 1\n}")
	must.ErrorContains(t, err, "other")
}

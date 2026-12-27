// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

func TestAllocations_Stop_Options(t *testing.T) {
	testutil.Parallel(t)

	c, requests := recordingServer(t, `{"EvalID":"e"}`)
	resp, err := c.Allocations().Stop(&Allocation{ID: "a"}, &QueryOptions{
		Region: "west", Namespace: "prod", Params: map[string]string{"no_shutdown_delay": "true"}})
	must.NoError(t, err)
	must.Eq(t, "e", resp.EvalID)
	_, err = c.Allocations().Stop(&Allocation{ID: "a"}, nil)
	must.NoError(t, err)
	must.Eq(t, []string{
		"PUT /v1/allocation/a/stop?namespace=prod&no_shutdown_delay=true&region=west",
		"PUT /v1/allocation/a/stop",
	}, requests())
}

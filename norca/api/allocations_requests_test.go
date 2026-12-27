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

// The calls that collect garbage get an answer without a body, with their
// options on the way.
func TestClient_CollectGarbage(t *testing.T) {
	testutil.Parallel(t)

	for _, body := range []string{"", "null"} {
		c, requests := recordingServer(t, body)
		q := &QueryOptions{Region: "west"}
		must.NoError(t, c.Allocations().GC(&Allocation{ID: "a"}, q))
		must.NoError(t, c.Nodes().GcAlloc("a", q))
		must.NoError(t, c.Nodes().GC("n", q))
		must.Eq(t, []string{
			"GET /v1/client/allocation/a/gc?region=west",
			"GET /v1/client/allocation/a/gc?region=west",
			"GET /v1/client/gc?node_id=n&region=west",
		}, requests())
	}
}

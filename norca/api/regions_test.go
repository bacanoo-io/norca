// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// The regions are the region of the agent only: every region is its own
// cluster, and a server of another region can't join.
func TestRegionsList(t *testing.T) {
	testutil.Parallel(t)
	c1, s1 := makeClient(t, nil, func(c *testutil.TestServerConfig) {
		c.Region = "regionA"
	})
	defer s1.Stop()

	c2, s2 := makeClient(t, nil, func(c *testutil.TestServerConfig) {
		c.Region = "regionB"
	})
	defer s2.Stop()

	_, err := c2.Agent().Join(s1.SerfAddr)
	must.ErrorContains(t, err, "every region is its own cluster")

	regions, err := c1.Regions().List()
	must.NoError(t, err)
	must.Eq(t, []string{"regionA"}, regions)
}

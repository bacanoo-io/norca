// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"

	"github.com/hashicorp/serf/serf"
)

// serfMergeDelegate is used to handle a cluster merge on the gossip ring, and
// every member that is announced alive. It refuses a member that is no
// server, and a server of another region: every region is its own cluster,
// so the servers of a region gossip only with each other. A join of a server
// of another region fails with the error, which names both regions.
type serfMergeDelegate struct {
	// region is the region of this server.
	region string
}

func (md *serfMergeDelegate) NotifyMerge(members []*serf.Member) error {
	for _, m := range members {
		ok, parts := isNomadServer(*m)
		if !ok {
			return fmt.Errorf("member %q is not a server", m.Name)
		}
		if parts.Region != md.region {
			return fmt.Errorf("member %q is a server of region %q, and this server is of region %q: "+
				"every region is its own cluster, and its servers join only the servers of the region",
				m.Name, parts.Region, md.region)
		}
	}
	return nil
}

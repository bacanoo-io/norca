// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A client that is back counts the time of stop_after_client_disconnect anew, whatever a plan knew
// when it was made. So an allocation of such a group is only lost while its node is unresponsive: the
// time the servers wait then starts after the last time the client was there.

// LostWithClientBack returns which of the stops of a plan on this node mark an allocation lost
// that its client may still run for longer than the plan reckons.
func (s *StateStore) LostWithClientBack(nodeID string, stops []*structs.Allocation) ([]string, error) {
	// Most stops are of allocations that are not lost, and most lost ones are on a node that is down
	var ids []string
	looked := false
	for _, stop := range stops {
		if stop.ClientStatus != structs.AllocClientStatusLost {
			continue
		}
		if !looked {
			looked = true
			if back, err := s.clientBack(nodeID); err != nil || !back {
				return nil, err
			}
		}
		exist, err := s.AllocByID(nil, stop.ID)
		if err != nil {
			return nil, err
		}
		if exist != nil && !exist.ClientTerminalStatus() && exist.ShouldClientStop() {
			ids = append(ids, exist.ID)
		}
	}
	return ids, nil
}

// clientBack returns whether the node is there and not unresponsive.
func (s *StateStore) clientBack(nodeID string) (bool, error) {
	node, err := s.NodeByID(nil, nodeID)
	return node != nil && !node.UnresponsiveStatus(), err
}

// refuseLostWithClientBack returns an error when one of the stops of a plan marks an allocation lost
// whose client came back after the plan was checked.
func (s *StateStore) refuseLostWithClientBack(stops []*structs.Allocation) error {
	for len(stops) > 0 {
		nodeID, n := stops[0].NodeID, 1
		for n < len(stops) && stops[n].NodeID == nodeID {
			n++
		}
		ids, err := s.LostWithClientBack(nodeID, stops[:n])
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			return fmt.Errorf("allocation %s is not lost: its client is back on node %s", ids[0], nodeID)
		}
		stops = stops[n:]
	}
	return nil
}

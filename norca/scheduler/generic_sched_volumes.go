// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxFewNodes is on how many nodes an allocation is tried without counting it for
// maxVolumeRetries: a volume is often on one node, or in one rack.
const maxFewNodes = 100

// volumeReach tells on which nodes an allocation can use its own volumes.
type volumeReach struct {
	// unusable is set when there is none.
	unusable bool

	// key is the same for the allocations of a group that fail together: when one of them
	// finds no node, the others do not either.
	key string

	// nodes holds the IDs of the nodes when these are few, else nil.
	nodes []string
}

// volumeNodes holds which nodes of the job have a volume or a plugin.
type volumeNodes struct {
	host map[string][]string        // the IDs of the nodes, by the name of the host volume
	csi  map[string]*csiPluginNodes // by the ID of the plugin
}

// csiPluginNodes holds the nodes on which a CSI plugin is healthy.
type csiPluginNodes struct {
	nodes     []*structs.Node
	bySegment map[[2]string][]*structs.Node // by each segment of their topology

	// reached holds the answers of within, by topologyKey.
	reached map[string][]string
}

func newVolumeNodes(nodes []*structs.Node) *volumeNodes {
	v := &volumeNodes{host: make(map[string][]string), csi: make(map[string]*csiPluginNodes)}
	for _, node := range nodes {
		for source := range node.HostVolumes {
			v.host[source] = append(v.host[source], node.ID)
		}
		for id, info := range node.CSINodePlugins {
			if !info.Healthy {
				continue
			}
			plugin := v.csi[id]
			if plugin == nil {
				plugin = &csiPluginNodes{bySegment: make(map[[2]string][]*structs.Node), reached: make(map[string][]string)}
				v.csi[id] = plugin
			}
			plugin.nodes = append(plugin.nodes, node)
			if info.NodeInfo != nil && info.NodeInfo.AccessibleTopology != nil {
				for name, value := range info.NodeInfo.AccessibleTopology.Segments {
					segment := [2]string{name, value}
					plugin.bySegment[segment] = append(plugin.bySegment[segment], node)
				}
			}
		}
	}
	return v
}

// topologyKey is the same for two lists of the same topologies.
func topologyKey(topologies []*structs.CSITopology) string {
	var key strings.Builder
	for _, topology := range topologies {
		if topology == nil {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(topology.Segments)) {
			fmt.Fprintf(&key, "%q=%q,", name, topology.Segments[name])
		}
		key.WriteString(";")
	}
	return key.String()
}

// within returns the IDs of the nodes that can reach a volume of the plugin with the given
// topologies, in the order of the nodes. key is their topologyKey.
func (p *csiPluginNodes) within(pluginID string, topologies []*structs.CSITopology, key string) []string {
	if ids, ok := p.reached[key]; ok {
		return ids
	}
	// Each topology asks for all its segments, so the nodes with the rarest one do
	found := make(map[string]bool)
	for _, topology := range topologies {
		if topology == nil {
			continue
		}
		candidates := p.nodes
		for name, value := range topology.Segments {
			if with := p.bySegment[[2]string{name, value}]; len(with) < len(candidates) {
				candidates = with
			}
		}
		for _, node := range candidates {
			if node.CSINodePlugins[pluginID].NodeInfo.AccessibleTopology.MatchFound([]*structs.CSITopology{topology}) {
				found[node.ID] = true
			}
		}
	}
	var ids []string
	if len(found) > 0 {
		for _, node := range p.nodes {
			if found[node.ID] {
				ids = append(ids, node.ID)
			}
		}
	}
	p.reached[key] = ids
	return ids
}

// volumeReach returns on which of the nodes the allocation can use the volumes that are its
// own (per_alloc). It is unusable when one does not exist, is in use or takes no work, or when
// none of the nodes has it or a healthy plugin that reaches it. The answer needs no look at
// each node, and a group can have many of them.
func (s *GenericScheduler) volumeReach(tg *structs.TaskGroup, name string, nodes []*structs.Node) (volumeReach, error) {
	var keys []string
	var few []string // nil for all nodes
	narrow := func(ids []string) {
		if few != nil {
			ids = slices.DeleteFunc(slices.Clone(few), func(id string) bool { return !slices.Contains(ids, id) })
		}
		if len(ids) <= maxFewNodes {
			few = append([]string{}, ids...)
		}
	}
	for _, request := range slices.Sorted(maps.Keys(tg.Volumes)) {
		volume := tg.Volumes[request]
		if !volume.PerAlloc {
			continue
		}
		if s.volumeNodes == nil {
			s.volumeNodes = newVolumeNodes(nodes)
		}
		source := volume.Source + structs.AllocSuffix(name)
		switch volume.Type {
		case structs.VolumeTypeCSI:
			stored, err := s.state.CSIVolumeByID(nil, s.job.Namespace, source)
			if err != nil {
				return volumeReach{}, fmt.Errorf("failed to look up the volume %q: %w", source, err)
			}
			if stored == nil || csiVolumeReason(s.state, stored, volume, s.job.Namespace, s.job.ID) != "" {
				s.noteWaitsForVolumes(volume.Source)
				return volumeReach{unusable: true}, nil
			}
			plugin := s.volumeNodes.csi[stored.PluginID]
			if plugin == nil {
				return volumeReach{unusable: true}, nil
			}
			key := topologyKey(stored.Topologies)
			if len(stored.Topologies) > 0 {
				narrow(plugin.within(stored.PluginID, stored.Topologies, key))
			} else if len(plugin.nodes) <= maxFewNodes {
				ids := make([]string, 0, len(plugin.nodes))
				for _, node := range plugin.nodes {
					ids = append(ids, node.ID)
				}
				narrow(ids)
			}
			// One with claims can depend on their nodes
			if len(stored.ReadAllocs)+len(stored.WriteAllocs)+len(stored.ReadClaims)+len(stored.WriteClaims) > 0 {
				key = source
			}
			keys = append(keys, fmt.Sprintf("%q %q", stored.PluginID, key))
		case structs.VolumeTypeHost:
			narrow(s.volumeNodes.host[source])
			keys = append(keys, fmt.Sprintf("%q", source))
		}
	}
	return volumeReach{unusable: few != nil && len(few) == 0, key: strings.Join(keys, " "), nodes: few}, nil
}

// noteWaitsForVolumes notes that an allocation is not placed because its own CSI volume does
// not exist or takes no work now. The failure of the group can be another one, and does not
// tell that the evaluation waits for the volume.
func (s *GenericScheduler) noteWaitsForVolumes(source string) {
	if s.waitsForVolumes == nil {
		s.waitsForVolumes = make(map[string]struct{})
	}
	s.waitsForVolumes[source] = struct{}{}
}

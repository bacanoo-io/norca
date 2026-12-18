// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"sort"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/dustin/go-humanize"
)

func (c *PluginStatusCommand) csiBanner() {
	if !(c.json || len(c.template) > 0) {
		c.Ui.Output(c.Colorize().Color("[bold]Container Storage Interface[reset]"))
	}
}

func (c *PluginStatusCommand) csiStatus(client *api.Client, id string) int {
	if id == "" {
		c.csiBanner()
		plugs, _, err := client.CSIPlugins().List(nil)
		if err != nil {
			c.Ui.Error(fmt.Sprintf("Error querying CSI plugins: %s", err))
			return 1
		}

		if len(plugs) == 0 {
			// No output if we have no plugins
			c.Ui.Error("No CSI plugins")
		} else {
			str, err := c.csiFormatPlugins(plugs)
			if err != nil {
				c.Ui.Error(fmt.Sprintf("Error formatting: %s", err))
				return 1
			}
			c.Ui.Output(str)
		}
		return 0
	}

	// filter by plugin if a plugin ID was passed
	plugs, _, err := client.CSIPlugins().List(&api.QueryOptions{Prefix: id})
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error querying CSI plugins: %s", err))
		return 1
	}
	if len(plugs) == 0 {
		c.Ui.Error(fmt.Sprintf("No plugins(s) with prefix or ID %q found", id))
		return 1
	}
	match := pickPrefixMatch(plugs, id, func(p *api.CSIPluginListStub) string { return p.ID })
	if match == -1 {
		out, err := c.csiFormatPlugins(plugs)
		if err != nil {
			c.Ui.Error(fmt.Sprintf("Error formatting: %s", err))
			return 1
		}
		c.Ui.Error(fmt.Sprintf("Prefix matched multiple plugins\n\n%s", out))
		return 1
	}
	id = plugs[match].ID

	// Lookup matched a single plugin
	plug, _, err := client.CSIPlugins().Info(id, nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error querying plugin: %s", err))
		return 1
	}

	str, err := c.csiFormatPlugin(plug)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error formatting plugin: %s", err))
		return 1
	}

	c.Ui.Output(str)
	return 0
}

func (c *PluginStatusCommand) csiFormatPlugins(plugs []*api.CSIPluginListStub) (string, error) {
	// Sort the output by quota name
	sort.Slice(plugs, func(i, j int) bool { return plugs[i].ID < plugs[j].ID })

	if c.json || len(c.template) > 0 {
		out, err := Format(c.json, c.template, plugs)
		if err != nil {
			return "", fmt.Errorf("format error: %v", err)
		}
		return out, nil
	}

	rows := make([]string, len(plugs)+1)
	rows[0] = "ID|Provider|Controllers Healthy/Expected|Nodes Healthy/Expected"
	for i, p := range plugs {
		rows[i+1] = fmt.Sprintf("%s|%s|%d/%d|%d/%d",
			limit(p.ID, c.length),
			p.Provider,
			p.ControllersHealthy,
			p.ControllersExpected,
			p.NodesHealthy,
			p.NodesExpected,
		)
	}
	return formatList(rows), nil
}

func (c *PluginStatusCommand) csiFormatPlugin(plug *api.CSIPlugin) (string, error) {
	if c.json || len(c.template) > 0 {
		out, err := Format(c.json, c.template, plug)
		if err != nil {
			return "", fmt.Errorf("format error: %v", err)
		}
		return out, nil
	}

	output := []string{
		fmt.Sprintf("ID|%s", plug.ID),
		fmt.Sprintf("Provider|%s", plug.Provider),
		fmt.Sprintf("Version|%s", plug.Version),
		fmt.Sprintf("Controllers Healthy|%d", plug.ControllersHealthy),
		fmt.Sprintf("Controllers Expected|%d", plug.ControllersExpected),
		fmt.Sprintf("Nodes Healthy|%d", plug.NodesHealthy),
		fmt.Sprintf("Nodes Expected|%d", plug.NodesExpected),
	}

	// Exit early
	if c.short {
		return formatKV(output), nil
	}

	full := []string{formatKV(output)}

	if len(plug.Capacity) > 0 {
		full = append(full, c.Colorize().Color("\n[bold]Capacity[reset]"))
		full = append(full, formatPluginCapacity(plug.Capacity))
	}

	if c.verbose {
		controllerCaps := c.formatControllerCaps(plug.Controllers)
		if controllerCaps != "" {
			full = append(full, c.Colorize().Color("\n[bold]Controller Capabilities[reset]"))
			full = append(full, controllerCaps)
		}
		nodeCaps := c.formatNodeCaps(plug.Nodes)
		if nodeCaps != "" {
			full = append(full, c.Colorize().Color("\n[bold]Node Capabilities[reset]"))
			full = append(full, nodeCaps)
		}
		topos := c.formatTopology(plug.Nodes)
		if topos != "" {
			full = append(full, c.Colorize().Color("\n[bold]Accessible Topologies[reset]"))
			full = append(full, topos)
		}

	}

	// Format the allocs
	banner := c.Colorize().Color("\n[bold]Allocations[reset]")
	allocs := formatAllocListStubs(plug.Allocations, c.verbose, c.length)
	full = append(full, banner)
	full = append(full, allocs)
	return strings.Join(full, "\n"), nil
}

// csiCapability is one capability a CSI plugin may report, and whether it
// does.
type csiCapability struct {
	has  bool
	name string
}

// supportedCSICapabilities returns the names of the capabilities a plugin
// reports, and only those: each one is checked on its own.
func supportedCSICapabilities(caps []csiCapability) []string {
	names := []string{}
	for _, cap := range caps {
		if cap.has {
			names = append(names, cap.name)
		}
	}
	return names
}

func (c *PluginStatusCommand) formatControllerCaps(controllers map[string]*api.CSIInfo) string {
	caps := []string{}
	for _, controller := range controllers {
		info := controller.ControllerInfo
		if info == nil {
			continue
		}
		caps = supportedCSICapabilities([]csiCapability{
			{info.SupportsCreateDelete, "CREATE_DELETE_VOLUME"},
			{info.SupportsAttachDetach, "CONTROLLER_ATTACH_DETACH"},
			{info.SupportsListVolumes, "LIST_VOLUMES"},
			{info.SupportsGetCapacity, "GET_CAPACITY"},
			{info.SupportsCreateDeleteSnapshot, "CREATE_DELETE_SNAPSHOT"},
			{info.SupportsListSnapshots, "LIST_SNAPSHOTS"},
			{info.SupportsClone, "CLONE_VOLUME"},
			{info.SupportsReadOnlyAttach, "ATTACH_READONLY"},
			{info.SupportsExpand, "EXPAND_VOLUME"},
			{info.SupportsListVolumesAttachedNodes, "LIST_VOLUMES_PUBLISHED_NODES"},
			{info.SupportsCondition, "VOLUME_CONDITION"},
			{info.SupportsGet, "GET_VOLUME"},
		})
		break
	}

	if len(caps) == 0 {
		return ""
	}

	sort.StringSlice(caps).Sort()
	return "  " + strings.Join(caps, "\n  ")
}

func (c *PluginStatusCommand) formatNodeCaps(nodes map[string]*api.CSIInfo) string {
	caps := []string{}
	for _, node := range nodes {
		info := node.NodeInfo
		if info == nil {
			continue
		}
		caps = supportedCSICapabilities([]csiCapability{
			{node.RequiresTopologies, "VOLUME_ACCESSIBILITY_CONSTRAINTS"},
			{info.RequiresNodeStageVolume, "STAGE_UNSTAGE_VOLUME"},
			{info.SupportsStats, "GET_VOLUME_STATS"},
			{info.SupportsExpand, "EXPAND_VOLUME"},
			{info.SupportsCondition, "VOLUME_CONDITION"},
		})
		break
	}

	if len(caps) == 0 {
		return ""
	}

	sort.StringSlice(caps).Sort()
	return "  " + strings.Join(caps, "\n  ")
}

func (c *PluginStatusCommand) formatTopology(nodes map[string]*api.CSIInfo) string {
	rows := []string{"Node ID|Accessible Topology"}
	for nodeID, node := range nodes {
		if node.NodeInfo.AccessibleTopology != nil {
			segments := node.NodeInfo.AccessibleTopology.Segments
			segmentPairs := make([]string, 0, len(segments))
			for k, v := range segments {
				segmentPairs = append(segmentPairs, fmt.Sprintf("%s=%s", k, v))
			}
			rows = append(rows, fmt.Sprintf("%s|%s", nodeID[:8], strings.Join(segmentPairs, ",")))
		}
	}
	if len(rows) == 1 {
		return ""
	}
	return formatList(rows)
}

// formatPluginCapacity lists the capacity of the storage of a plugin, as its
// controllers report it (Norca).
func formatPluginCapacity(caps []*api.CSIPluginCapacity) string {
	rows := []string{"Topology|Available|Max Volume|Min Volume|Reported"}
	for _, cp := range caps {
		topo := "(all)"
		if cp.Topology != nil && len(cp.Topology.Segments) > 0 {
			pairs := make([]string, 0, len(cp.Topology.Segments))
			for k, v := range cp.Topology.Segments {
				pairs = append(pairs, k+"="+v)
			}
			sort.Strings(pairs)
			topo = strings.Join(pairs, ",")
		}
		avail, maxSize, minSize := humanize.IBytes(uint64(max(cp.AvailableCapacity, 0))), "-", "-"
		if cp.Error != "" {
			avail = "error: " + cp.Error
		}
		if cp.MaximumVolumeSize != nil {
			maxSize = humanize.IBytes(uint64(max(*cp.MaximumVolumeSize, 0)))
		}
		if cp.MinimumVolumeSize != nil {
			minSize = humanize.IBytes(uint64(max(*cp.MinimumVolumeSize, 0)))
		}
		rows = append(rows, fmt.Sprintf("%s|%s|%s|%s|%s", topo, avail, maxSize, minSize, formatTime(cp.At)))
	}
	return formatList(rows)
}

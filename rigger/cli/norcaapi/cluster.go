// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"context"
	"fmt"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
)

// Cluster is a Norca cluster (host.Cluster).
type Cluster struct {
	client *api.Client
}

var _ host.Cluster = (*Cluster)(nil)

// NewCluster returns the cluster of client.
func NewCluster(client *api.Client) *Cluster {
	return &Cluster{client: client}
}

// Info returns the version and the region of the agent the client talks
// to.
func (c *Cluster) Info(ctx context.Context) (host.ClusterInfo, error) {
	// Not Agent().Self(), which takes no options: the request would not end
	// with ctx.
	var self api.AgentSelf
	if _, err := c.client.Raw().Query("/v1/agent/self", &self, query(ctx, "")); err != nil {
		return host.ClusterInfo{}, fmt.Errorf("the agent of the cluster: %w", err)
	}

	// NorcaVersion, not Config.Version: that is the version of the API
	// Norca is compatible with.
	info := host.ClusterInfo{Version: self.NorcaVersion}

	if region, ok := self.Config["Region"].(string); ok {
		info.Region = region
	}

	return info, nil
}

// Region returns the region of the servers the client talks to, from
// /v1/regions, which needs no token: a token without agent:read learns the
// region too. Every region is its own cluster, so the list holds that
// region only; a cluster that names none is "".
func (c *Cluster) Region(ctx context.Context) (string, error) {
	var regions []string
	if _, err := c.client.Raw().Query("/v1/regions", &regions, query(ctx, "")); err != nil {
		return "", fmt.Errorf("the region of the servers: %w", err)
	}

	if len(regions) == 0 {
		return "", nil
	}

	return regions[0], nil
}

// Namespaces returns the names of the namespaces of the region.
func (c *Cluster) Namespaces(ctx context.Context) ([]string, error) {
	nss, _, err := c.client.Namespaces().List(query(ctx, ""))
	if err != nil {
		return nil, err
	}

	out := make([]string, 0, len(nss))
	for _, ns := range nss {
		out = append(out, ns.Name)
	}

	return out, nil
}

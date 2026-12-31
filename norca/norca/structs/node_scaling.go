// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

const (
	// NodeScalingGroup is the group of the kinds of node scaling, which the
	// core registers: NodeGroup (a capacity group of nodes) and NodeProvider
	// (an application that creates the machines of a platform).
	NodeScalingGroup = "norca.io"
	NodeGroupKind    = "NodeGroup"
	NodeProviderKind = "NodeProvider"
)

const (
	// NodeMetaNodeGroup is the meta key of a node with the name of the
	// NodeGroup the node scaling operator created it for.
	NodeMetaNodeGroup = "norca.node_group"
	// The node scaling operator gives each machine a name of its own (NodeMetaInstance),
	// and writes the request that it was made with and the time of it (RFC 3339) to its meta.
	NodeMetaInstance  = "norca.instance"
	NodeMetaRequest   = "norca.request"
	NodeMetaCreatedAt = "norca.created_at"
	// NodeMetaCertExpires is the meta key of a node with the expiry of its
	// certificate (RFC 3339), which the bootstrap of the node scaling
	// operator writes; a node that renews its certificate itself (norca-join)
	// has none.
	NodeMetaCertExpires = "norca.cert_expires"
	// NodeMetaLeaving is the meta key of an ineligible node that leaves the load
	// balancers before its drain: "true", written by the node scaling operator.
	NodeMetaLeaving = "norca.lb.leaving"
	// NodeMetaScaleStandby is the meta key of a node that no provider made, with the
	// names of the NodeGroups that it stands by for, separated by commas.
	NodeMetaScaleStandby = "norca.scale_standby"
)

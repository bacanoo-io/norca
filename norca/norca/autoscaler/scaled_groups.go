// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
)

// ScaledGroupKeys returns the task groups a scaling policy scales: its
// target group, and every group its checks name through the
// /<group>/<job>@<namespace> suffix of a built-in metric (Metric) or of a
// nomad-apm query (a check without a source, or of one of the sources in
// nomadAPMs: the APMs backed by the nomad-apm driver, see
// Config.NomadAPMNames). Queries of other sources are not read. The target
// comes first; a group appears once. It returns nil for a disabled policy and
// for a policy without a task group (a cluster, node group or task policy).
func ScaledGroupKeys(p *structs.ScalingPolicy, nomadAPMs []string) []metricsstore.GroupKey {
	if p == nil || !p.Enabled {
		return nil
	}
	target, ok := targetKeyFromPolicy(p)
	if !ok || target.kind != "" {
		return nil
	}
	keys := []metricsstore.GroupKey{{Namespace: target.namespace, Job: target.job, Group: target.group}}

	for _, ref := range CheckGroupRefs(p, nomadAPMs) {
		if !containsKey(keys, ref.Group) {
			keys = append(keys, ref.Group)
		}
	}
	return keys
}

// CheckGroupRef is a task group that a check of a scaling policy names
// through the /<group>/<job>@<namespace> suffix.
type CheckGroupRef struct {
	// Check is the name of the check.
	Check string

	// Group is the task group the suffix names.
	Group metricsstore.GroupKey
}

// CheckGroupRefs returns, in the order of the checks, the task groups the
// checks of a policy name through the /<group>/<job>@<namespace> suffix of a
// built-in metric (Metric) or of a nomad-apm query (a check without a source,
// or of one of the sources in nomadAPMs). Queries of other sources are not
// read, and a check whose suffix does not parse names no group. It reads the
// typed checks of the policy, whether the policy is enabled or not.
func CheckGroupRefs(p *structs.ScalingPolicy, nomadAPMs []string) []CheckGroupRef {
	if p == nil {
		return nil
	}
	var refs []CheckGroupRef
	for _, c := range p.Checks {
		if c == nil {
			continue
		}
		var q string
		switch {
		case c.Metric != "":
			q = c.Metric
		case c.Source == "" || c.Source == plugins.InternalAPMNomad || slices.Contains(nomadAPMs, c.Source):
			q = c.Query
		default:
			continue
		}
		_, key, suffixed, err := SplitGroupSuffix(q)
		if err != nil || !suffixed {
			continue
		}
		refs = append(refs, CheckGroupRef{Check: c.Name, Group: key})
	}
	return refs
}

func containsKey(keys []metricsstore.GroupKey, key metricsstore.GroupKey) bool {
	for _, k := range keys {
		if k == key {
			return true
		}
	}
	return false
}

// ScaledObjectKeys returns the custom object an enabled scaling policy of a
// task group scales through its target block, with the namespace the values
// reported for it are kept under (empty for an object of a cluster-scoped
// kind, which is read from store and added to ws). It returns nil for a policy
// that is disabled, that scales no custom object (its task group, a node group
// or a cluster) or whose target block is invalid.
func ScaledObjectKeys(ws memdb.WatchSet, store *state.StateStore, p *structs.ScalingPolicy) []metricsstore.ObjectKey {
	if p == nil || !p.Enabled || p.Target[structs.ScalingTargetNodeGroup] != "" {
		return nil
	}
	if _, ok := targetKeyFromPolicy(p); !ok {
		return nil
	}
	o, err := objectTargetFromPolicy(p)
	if err != nil || o == nil {
		return nil
	}
	key := objectReportKey(ws, store, o)
	return []metricsstore.ObjectKey{{Namespace: key.namespace, Kind: key.job, Name: key.group}}
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"maps"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
)

// ScaledGroupKeys returns the task groups a scaling policy scales: its
// target group, and every group named through the /<group>/<job>@<namespace>
// suffix by a check the built-in autoscaler evaluates (CheckGroupRefs). The
// target comes first; a group appears once. It returns nil for a disabled
// policy and for a policy without a task group (a cluster, node group or task
// policy).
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

// CheckGroupRefs returns, in check order, the task groups named through the
// /<group>/<job>@<namespace> suffix by the checks the built-in autoscaler
// evaluates (evaluatedPolicy: the typed checks, or the checks of the
// document when there are no typed ones), whether the policy is enabled or
// not. It reads the query of a check of a nomad-apm source (no source,
// nomad-apm, or one of the sources in nomadAPMs: the APMs backed by the
// nomad-apm driver, see Config.NomadAPMNames), and a typed built-in metric
// (Metric) whatever the source of its check. A check whose suffix does not
// parse names no group.
func CheckGroupRefs(p *structs.ScalingPolicy, nomadAPMs []string) []CheckGroupRef {
	if p == nil {
		return nil
	}
	sp, tp := evaluatedPolicy(p, nil)
	metrics := map[string]bool{}
	for _, c := range tp.Checks {
		if c != nil && c.Metric != "" {
			metrics[c.Name] = true
		}
	}
	var refs []CheckGroupRef
	for _, c := range sp.Checks {
		if c == nil {
			continue
		}
		nomadAPM := c.Source == "" || c.Source == plugins.InternalAPMNomad || slices.Contains(nomadAPMs, c.Source)
		if nomadAPM || metrics[c.Name] {
			refs = appendGroupRef(refs, c.Name, c.Query)
		}
	}
	return refs
}

// SuffixedCheckGroupRefs returns the task groups named through the
// /<group>/<job>@<namespace> suffix by any check an engine may read, whatever
// its source, since a source that is not a nomad-apm one now may be
// configured as one later: the checks the built-in autoscaler evaluates
// (evaluatedPolicy), then both the metric and the query of every typed check
// and of every check of the document, which an external engine may read.
// Each check and group appears once.
func SuffixedCheckGroupRefs(p *structs.ScalingPolicy) []CheckGroupRef {
	if p == nil {
		return nil
	}
	sp, tp := evaluatedPolicy(p, nil)
	var refs []CheckGroupRef
	for _, c := range sp.Checks {
		if c != nil {
			refs = appendGroupRef(refs, c.Name, c.Query)
		}
	}
	for _, c := range tp.Checks {
		if c != nil {
			refs = appendGroupRef(refs, c.Name, c.Metric)
			refs = appendGroupRef(refs, c.Name, c.Query)
		}
	}
	for _, c := range documentCheckQueries(p) {
		refs = appendGroupRef(refs, c.name, c.metric)
		refs = appendGroupRef(refs, c.name, c.query)
	}
	return refs
}

// appendGroupRef appends the group the query of the check names through the
// suffix, unless it names none or refs has it already.
func appendGroupRef(refs []CheckGroupRef, check, query string) []CheckGroupRef {
	_, key, suffixed, err := SplitGroupSuffix(query)
	if err != nil || !suffixed {
		return refs
	}
	ref := CheckGroupRef{Check: check, Group: key}
	if slices.Contains(refs, ref) {
		return refs
	}
	return append(refs, ref)
}

// documentCheckQuery is the metric and the query a check block of the policy
// document sets.
type documentCheckQuery struct {
	name, metric, query string
}

// documentCheckQueries returns the metric and the query of every check block
// of the policy document, by check name. The document parser keeps only one
// of them (the query when both are set).
func documentCheckQueries(p *structs.ScalingPolicy) []documentCheckQuery {
	blocks, ok := normalizeBlocks(p.Policy[keyChecks]).([]interface{})
	if !ok {
		return nil
	}
	checks := parseBlocks(blocks)
	names := slices.Sorted(maps.Keys(checks))
	out := make([]documentCheckQuery, 0, len(names))
	for _, name := range names {
		body := parseBlock(normalizeBlocks(checks[name]))
		if body == nil {
			continue
		}
		metric, _ := body[keyMetric].(string)
		query, _ := body[keyQuery].(string)
		out = append(out, documentCheckQuery{name: name, metric: metric, query: query})
	}
	return out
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

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"encoding/json"
	"fmt"

	memdb "github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// Load reads the state into the form of the checker. The objects are those of
// the state: nobody may change them.
func Load(s *state.StateStore) (*check.Cluster, error) {
	c := &check.Cluster{
		Window:     scheduler.RescheduleWindowSize,
		Nodes:      map[string]*structs.Node{},
		Pools:      map[string]*structs.NodePool{},
		Namespaces: map[string]string{},
		Usages:     map[string]*structs.QuotaUsage{},
		Region:     s.Config().Region,
	}
	var failed error
	each := func(iter memdb.ResultIterator, err error) func(func(any) bool) {
		return func(yield func(any) bool) {
			if err != nil {
				failed = err
				return
			}
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				if !yield(raw) {
					return
				}
			}
		}
	}
	for raw := range each(s.Nodes(nil)) {
		n := raw.(*structs.Node)
		c.Nodes[n.ID] = n
	}
	for raw := range each(s.NodePools(nil, state.SortDefault)) {
		p := raw.(*structs.NodePool)
		c.Pools[p.Name] = p
	}
	for raw := range each(s.Jobs(nil)) {
		c.Jobs = append(c.Jobs, raw.(*structs.Job))
	}
	for raw := range each(s.Allocs(nil, state.SortDefault)) {
		c.Allocs = append(c.Allocs, raw.(*structs.Allocation))
	}
	for raw := range each(s.Evals(nil, state.SortDefault)) {
		c.Evals = append(c.Evals, raw.(*structs.Evaluation))
	}
	for raw := range each(s.Deployments(nil, state.SortDefault)) {
		c.Deployments = append(c.Deployments, raw.(*structs.Deployment))
	}
	for raw := range each(s.Namespaces(nil)) {
		ns := raw.(*structs.Namespace)
		c.Namespaces[ns.Name] = ns.Quota
	}
	for raw := range each(s.QuotaSpecs(nil, state.SortDefault)) {
		c.Quotas = append(c.Quotas, raw.(*structs.QuotaSpec))
	}
	for raw := range each(s.QuotaUsages(nil, state.SortDefault)) {
		u := raw.(*structs.QuotaUsage)
		c.Usages[u.Name] = u
	}
	return c, failed
}

// mustJSON copies in to out through JSON. Specs always survive that.
func mustJSON(in, out any) {
	data, err := json.Marshal(in)
	if err == nil {
		err = json.Unmarshal(data, out)
	}
	if err != nil {
		panic(fmt.Sprintf("simtest: %T is not plain data: %v", in, err))
	}
}

// compact writes a spec without what is zero in it.
func compact(spec any) string {
	var tree any
	mustJSON(spec, &tree)
	data, err := json.Marshal(prune(tree))
	if err != nil {
		panic(err)
	}
	return string(data)
}

// prune drops the zero values of a JSON tree, and the objects and lists that
// are empty. An element of a list stays.
func prune(tree any) any {
	switch v := tree.(type) {
	case map[string]any:
		for k := range v {
			switch v[k] = prune(v[k]); x := v[k].(type) {
			case nil:
				delete(v, k)
			case map[string]any:
				if len(x) == 0 {
					delete(v, k)
				}
			case []any:
				if len(x) == 0 {
					delete(v, k)
				}
			default:
				if x == "" || x == 0.0 || x == false {
					delete(v, k)
				}
			}
		}
	case []any:
		for i := range v {
			v[i] = prune(v[i])
		}
	}
	return tree
}

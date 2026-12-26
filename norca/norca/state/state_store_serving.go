// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"encoding/binary"
	"fmt"

	"github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// indexServing has an entry for each group that a deployment serves, and for each whose rollout
// failed.
const indexServing = "serving"

// servingGroupIndexer indexes a deployment by the groups whose places were all to get its version
// (Deployment.Rollout). The entries of a group are in the order of the version and then of the
// creation, and those of failed rollouts come before all others. So the last one is the deployment
// of the version that serves, or when none does, that of the newest one that failed.
type servingGroupIndexer struct{}

// FromObject implements memdb.MultiIndexer.
func (servingGroupIndexer) FromObject(obj any) (bool, [][]byte, error) {
	d, ok := obj.(*structs.Deployment)
	if !ok {
		return false, nil, fmt.Errorf("object %#v is not a Deployment", obj)
	}
	keys := make([][]byte, 0, len(d.TaskGroups))
	for group := range d.TaskGroups {
		if rollout := d.Rollout(group); rollout == structs.RolloutServes || rollout == structs.RolloutFailed {
			key := servingGroupPrefix(d.Namespace, d.JobID, d.JobCreateIndex, group)
			key = append(key, byte(rollout))
			key = binary.BigEndian.AppendUint64(key, d.JobVersion)
			key = binary.BigEndian.AppendUint64(key, d.CreateIndex)
			keys = append(keys, key)
		}
	}
	return len(keys) > 0, keys, nil
}

// FromArgs implements memdb.Indexer. The arguments are the namespace, the ID and the create
// index of the job, and the name of the group.
func (servingGroupIndexer) FromArgs(args ...any) ([]byte, error) {
	if len(args) != 4 {
		return nil, fmt.Errorf("must provide four arguments, not %d", len(args))
	}
	namespace, ok1 := args[0].(string)
	jobID, ok2 := args[1].(string)
	createIndex, ok3 := args[2].(uint64)
	group, ok4 := args[3].(string)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, fmt.Errorf("arguments must be a string, a string, a uint64 and a string: %#v", args)
	}
	return servingGroupPrefix(namespace, jobID, createIndex, group), nil
}

// PrefixFromArgs implements memdb.PrefixIndexer: the arguments never have the whole key.
func (i servingGroupIndexer) PrefixFromArgs(args ...any) ([]byte, error) {
	return i.FromArgs(args...)
}

func servingGroupPrefix(namespace, jobID string, createIndex uint64, group string) []byte {
	key := make([]byte, 0, len(namespace)+len(jobID)+len(group)+3+3*8)
	key = append(append(key, namespace...), 0)
	key = append(append(key, jobID...), 0)
	key = binary.BigEndian.AppendUint64(key, createIndex)
	return append(append(key, group...), 0)
}

// ServingDeployment returns the deployment of the version of a group that is placed while a later
// one waits or has failed: that of the newest version that serves the group (Deployment.Serves).
// When there is none, it is that of the newest one whose rollout failed, or nil.
func (s *StateStore) ServingDeployment(ws memdb.WatchSet, namespace, jobID string, jobCreateIndex uint64, group string) (*structs.Deployment, error) {
	return s.servingDeploymentTxn(ws, s.db.ReadTxn(), namespace, jobID, jobCreateIndex, group)
}

func (s *StateStore) servingDeploymentTxn(ws memdb.WatchSet, txn *txn, namespace, jobID string, jobCreateIndex uint64, group string) (*structs.Deployment, error) {
	watchCh, raw, err := txn.LastWatch("deployment", indexServing+"_prefix", namespace, jobID, jobCreateIndex, group)
	if err != nil {
		return nil, fmt.Errorf("failed to look up the deployment that serves group %q of job %q: %w", group, jobID, err)
	}
	ws.Add(watchCh)
	if raw == nil {
		return nil, nil
	}
	return raw.(*structs.Deployment), nil
}

// servingVersions returns the versions of a job that places get while its current one, the first
// of versions, waits for its approval or for the promotion of its canaries, or once its rollout
// has failed. versions are all that are stored. A group that the current version removes counts
// too: the version that it runs is among them, since it is kept from the first later version on.
// So does a job that is stopped: it may be started again.
func (s *StateStore) servingVersions(txn *txn, versions []*structs.Job) (map[uint64]bool, error) {
	job, serving := versions[0], make(map[uint64]bool)
	if job.Type != structs.JobTypeService || !job.Gated && !job.HasUpdateStrategy() {
		return serving, nil
	}
	newest := make(map[string]uint64)
	for _, version := range versions {
		for _, tg := range version.TaskGroups {
			if _, seen := newest[tg.Name]; seen {
				continue
			}
			iter, err := txn.GetReverse("deployment", indexServing+"_prefix", job.Namespace, job.ID, job.CreateIndex, tg.Name)
			if err != nil {
				return nil, fmt.Errorf("failed to look up the deployments that serve group %q of job %q: %w", tg.Name, job.ID, err)
			}
			newest[tg.Name] = 0
			// One that still runs can fail, and then the one before it serves
			for i := range 2 {
				d, _ := iter.Next().(*structs.Deployment)
				if d == nil {
					break
				}
				serving[d.JobVersion] = true
				if !d.Active() || i > 0 {
					if d.Serves(tg.Name) {
						newest[tg.Name] = d.JobVersion
					}
					break
				}
			}
		}
	}

	// A version without an update block has no deployment, and another one is collected. The
	// allocations tell it. The newest stable one is kept anyway.
	iter, err := txn.Get("allocs", "job", job.Namespace, job.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to look up the allocations of job %q: %w", job.ID, err)
	}
	var live []*structs.Allocation
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		if alloc := raw.(*structs.Allocation); !alloc.ServerTerminalStatus() {
			live = append(live, alloc)
		}
	}
	if iter, err = txn.Get("deployment", "job", job.Namespace, job.ID); err != nil {
		return nil, fmt.Errorf("failed to look up the deployments of job %q: %w", job.ID, err)
	}
	var deployments []*structs.Deployment
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		deployments = append(deployments, raw.(*structs.Deployment))
	}
	for group, placed := range structs.PlacedVersions(job, deployments, live) {
		if placed.Version >= newest[group] {
			serving[placed.Version] = true
		}
	}
	return serving, nil
}

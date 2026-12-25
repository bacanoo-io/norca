// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"encoding/binary"
	"fmt"

	"github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// indexServing has an entry for each group that a deployment serves.
const indexServing = "serving"

// servingGroupIndexer indexes a deployment by the groups that its version runs for good
// (Deployment.Serves). The entries of a group are in the order of the version and then of the
// creation, so that the last one is the deployment of the version that runs now.
type servingGroupIndexer struct{}

// FromObject implements memdb.MultiIndexer.
func (servingGroupIndexer) FromObject(obj any) (bool, [][]byte, error) {
	d, ok := obj.(*structs.Deployment)
	if !ok {
		return false, nil, fmt.Errorf("object %#v is not a Deployment", obj)
	}
	keys := make([][]byte, 0, len(d.TaskGroups))
	for group := range d.TaskGroups {
		if d.Serves(group) {
			key := servingGroupPrefix(d.Namespace, d.JobID, d.JobCreateIndex, group)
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

// ServingDeployment returns the deployment of the version of a group that is placed while the
// canaries of a later one are not promoted: that of the newest version that the group runs for
// good (Deployment.Serves). It is nil when there is none.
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

// servingVersions returns the versions of a job that run while its current one, the first
// of versions, waits for its approval or for the promotion of its canaries. versions are all
// that are stored. A group that the current version removes counts too: the version that it runs
// is among them, since it is kept from the first later version on.
func (s *StateStore) servingVersions(txn *txn, versions []*structs.Job) (map[uint64]bool, error) {
	job, serving := versions[0], make(map[uint64]bool)
	if job.Stopped() || !job.RunsOlderGroups() {
		return serving, nil
	}
	seen, unknown := make(map[string]bool), make(map[string]bool)
	for _, version := range versions {
		for _, tg := range version.TaskGroups {
			if seen[tg.Name] {
				continue
			}
			seen[tg.Name] = true
			d, err := s.servingDeploymentTxn(nil, txn, job.Namespace, job.ID, job.CreateIndex, tg.Name)
			if err != nil {
				return nil, err
			}
			if d != nil {
				serving[d.JobVersion] = true
			} else if version == job {
				unknown[tg.Name] = true
			}
		}
	}
	if len(unknown) == 0 {
		return serving, nil
	}

	// The deployment is collected, or there never was one. The allocations tell it.
	newest := make(map[string]uint64, len(unknown))
	iter, err := txn.Get("allocs", "job", job.Namespace, job.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to look up the allocations of job %q: %w", job.ID, err)
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		alloc := raw.(*structs.Allocation)
		if alloc.Job != nil && alloc.Job.CreateIndex == job.CreateIndex && !alloc.ServerTerminalStatus() &&
			!alloc.DeploymentStatus.IsCanary() && unknown[alloc.TaskGroup] {
			newest[alloc.TaskGroup] = max(newest[alloc.TaskGroup], alloc.Job.Version)
		}
	}
	for _, version := range newest {
		serving[version] = true
	}
	return serving, nil
}

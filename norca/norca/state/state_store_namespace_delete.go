// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"

	memdb "github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// NamespaceContents counts what keeps the namespace from being deleted.
func (s *StateStore) NamespaceContents(ws memdb.WatchSet, namespace string) (*structs.NamespaceContents, error) {
	return s.namespaceContentsTxn(s.db.ReadTxn(), ws, namespace)
}

func (s *StateStore) namespaceContentsTxn(txn *txn, ws memdb.WatchSet, namespace string) (*structs.NamespaceContents, error) {
	c := &structs.NamespaceContents{Namespace: namespace}
	for _, t := range []struct {
		table string
		index string
		args  []any
		count func(row any)
	}{
		{"jobs", indexID + "_prefix", []any{namespace, ""}, func(row any) {
			if row.(*structs.Job).Status == structs.JobStatusDead {
				c.DeadJobs++
			} else {
				c.Jobs++
			}
		}},
		{tableCSIVolumes, indexID + "_prefix", []any{namespace, ""}, func(any) { c.Volumes++ }},
		{TableVariables, indexID + "_prefix", []any{namespace, ""}, func(any) { c.Variables++ }},
		{TableCustomObjects, indexNamespace, []any{namespace}, func(row any) {
			switch obj := row.(*structs.CustomObject); {
			case obj.Group != structs.RiggerObjectGroup || obj.Kind != structs.RiggerOperationKind:
				c.Objects++
			case obj.Status["phase"] == structs.RiggerOperationRunning:
				c.Operations++
			}
		}},
		{TableServiceRegistrations, indexID + "_prefix", []any{namespace, ""}, func(row any) {
			if row.(*structs.ServiceRegistration).IsExternal() {
				c.ExternalServices++
			}
		}},
		{TableSecrets, indexID + "_prefix", []any{namespace, ""}, func(any) { c.Secrets++ }},
		{TableSecretEngines, indexID + "_prefix", []any{namespace, ""}, func(any) { c.SecretEngines++ }},
		{TableSecretLeases, indexEngine + "_prefix", []any{namespace, ""}, func(row any) {
			if !row.(*structs.SecretLease).Revoked {
				c.SecretLeases++
			}
		}},
	} {
		iter, err := txn.Get(t.table, t.index, t.args...)
		if err != nil {
			return nil, fmt.Errorf("%s lookup failed: %w", t.table, err)
		}
		ws.Add(iter.WatchCh())
		for row := iter.Next(); row != nil; row = iter.Next() {
			t.count(row)
		}
	}
	return c, nil
}

// deleteNamespaceRowsTxn deletes what goes with a namespace. The caller has
// checked that nothing keeps the namespace, so what is found is meant to go:
// secrets and secret engines are here only when the request deletes them, and
// their leases are all revoked.
func deleteNamespaceRowsTxn(txn *txn, index uint64, namespace string, leasesIndex uint64) error {
	for _, t := range []struct {
		table string
		index string
		args  []any
	}{
		{TableServiceIntentions, indexNamespace, []any{namespace}},
		{TableNetworkPolicies, indexNamespace, []any{namespace}},
		{TableSecrets, indexID + "_prefix", []any{namespace, ""}},
		// All versions of the secrets. A namespace has no "/" in its name.
		{TableSecretStoreBlobs, indexID + "_prefix", []any{structs.SecretKVPrefix + "/meta/" + namespace + "/"}},
		{TableSecretStoreBlobs, indexID + "_prefix", []any{structs.SecretKVPrefix + "/data/" + namespace + "/"}},
		{TableSecretEngines, indexID + "_prefix", []any{namespace, ""}},
		{TableSecretLeases, indexEngine + "_prefix", []any{namespace, ""}},
	} {
		iter, err := txn.Get(t.table, t.index, t.args...)
		if err != nil {
			return fmt.Errorf("%s lookup failed: %w", t.table, err)
		}
		var rows []any
		for row := iter.Next(); row != nil; row = iter.Next() {
			// The lease is the only record of its revocation until the
			// backend has it, and the leader has not sent this one.
			if lease, ok := row.(*structs.SecretLease); ok && leasesIndex != 0 && lease.ModifyIndex > leasesIndex {
				return structs.ErrSecretEngineLeasesChanged
			}
			rows = append(rows, row)
		}
		if len(rows) == 0 {
			continue
		}
		for _, row := range rows {
			if err := txn.Delete(t.table, row); err != nil {
				return fmt.Errorf("%s deletion failed: %w", t.table, err)
			}
		}
		if err := txn.Insert(tableIndex, &IndexEntry{t.table, index}); err != nil {
			return fmt.Errorf("index update failed: %w", err)
		}
	}
	return nil
}

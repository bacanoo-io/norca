// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"errors"
	"fmt"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
)

// TableRiggerStackRecords holds the records of the stacks of Rigger, by
// namespace and stack name: what the servers applied last of each.
const TableRiggerStackRecords = "rigger_stack_records"

func init() {
	RegisterSchemaFactories(riggerStackRecordsTableSchema)
	MsgTypeEvents[structs.RiggerOperationWriteRequestType] = structs.TypeCustomObjectUpserted
	tableEventFuncs[TableRiggerStackRecords] = riggerStackEventFromChange
}

// riggerStackRecordsTableSchema returns the MemDB schema of the
// rigger_stack_records table.
func riggerStackRecordsTableSchema() *memdb.TableSchema {
	return &memdb.TableSchema{
		Name: TableRiggerStackRecords,
		Indexes: map[string]*memdb.IndexSchema{
			indexID: {
				Name:         indexID,
				AllowMissing: false,
				Unique:       true,
				Indexer: &memdb.CompoundIndex{
					Indexes: []memdb.Indexer{
						&memdb.StringFieldIndex{Field: "Namespace"},
						&memdb.StringFieldIndex{Field: "Stack"},
					},
				},
			},
			indexNamespace: {
				Name:         indexNamespace,
				AllowMissing: false,
				Unique:       false,
				Indexer:      &memdb.StringFieldIndex{Field: "Namespace"},
			},
		},
	}
}

// RiggerStackRecord returns the record of a stack, nil without one.
func (s *StateStore) RiggerStackRecord(ws memdb.WatchSet, namespace, stack string) (*structs.RiggerStackRecord, error) {
	return riggerStackRecordTxn(s.db.ReadTxn(), ws, namespace, stack)
}

func riggerStackRecordTxn(txn ReadTxn, ws memdb.WatchSet, namespace, stack string) (*structs.RiggerStackRecord, error) {
	watchCh, raw, err := txn.FirstWatch(TableRiggerStackRecords, indexID, namespace, stack)
	if err != nil {
		return nil, fmt.Errorf("stack record lookup failed: %w", err)
	}
	ws.Add(watchCh)

	if raw == nil {
		return nil, nil
	}
	return raw.(*structs.RiggerStackRecord), nil
}

// RiggerStackRecords returns an iterator over the records of all stacks.
func (s *StateStore) RiggerStackRecords(ws memdb.WatchSet) (memdb.ResultIterator, error) {
	txn := s.db.ReadTxn()

	iter, err := txn.Get(TableRiggerStackRecords, indexID)
	if err != nil {
		return nil, fmt.Errorf("stack records lookup failed: %w", err)
	}
	ws.Add(iter.WatchCh())

	return iter, nil
}

// ApplyRiggerOperation writes an operation of Rigger and the record of its
// stack in one transaction (structs.RiggerOperationWriteRequest): a
// conflict of the check-and-set of the operation writes neither.
func (s *StateStore) ApplyRiggerOperation(msgType structs.MessageType, index uint64, req *structs.RiggerOperationWriteRequest) error {
	if req == nil {
		return errors.New("missing operation write")
	}

	txn := s.db.WriteTxnMsgT(msgType, index)
	defer txn.Abort()

	if req.Object != nil {
		if err := upsertCustomObjectTxn(txn, index, req.Object, req.ExpectedModifyIndex); err != nil {
			return err
		}
	}

	if req.Record != nil {
		if err := writeRiggerStackRecordTxn(txn, index, req.Record, req.DeleteRecord); err != nil {
			return err
		}
	}

	return txn.Commit()
}

// writeRiggerStackRecordTxn writes the record of a stack, or deletes the
// record of the stack it names (remove). A record that succeeded is written
// only over the record its own operation wrote as it started, not yet
// succeeded; otherwise nothing is written.
func writeRiggerStackRecordTxn(txn *txn, index uint64, rec *structs.RiggerStackRecord, remove bool) error {
	if rec.Namespace == "" || rec.Stack == "" {
		return errors.New("a stack record names no namespace or no stack")
	}

	existing, err := riggerStackRecordTxn(txn, nil, rec.Namespace, rec.Stack)
	if err != nil {
		return err
	}

	if remove {
		if existing == nil {
			return nil
		}
		if err := txn.Delete(TableRiggerStackRecords, existing); err != nil {
			return fmt.Errorf("stack record deletion failed: %w", err)
		}
		return touchRiggerStackRecordsTxn(txn, index)
	}

	// A record of a full apply follows only the start of its own apply:
	// the end of an apply that a leader ran past the loss of its
	// leadership, after the next leader marked it interrupted or started
	// another, does not say that the stack is unchanged.
	if rec.Succeeded && (existing == nil || existing.Operation != rec.Operation || existing.Succeeded) {
		return nil
	}

	rec = rec.Copy()
	rec.CreateIndex, rec.ModifyIndex = index, index
	if existing != nil {
		rec.CreateIndex = existing.CreateIndex
	}

	if err := txn.Insert(TableRiggerStackRecords, rec); err != nil {
		return fmt.Errorf("stack record insert failed: %w", err)
	}
	return touchRiggerStackRecordsTxn(txn, index)
}

func touchRiggerStackRecordsTxn(txn *txn, index uint64) error {
	if err := txn.Insert(tableIndex, &IndexEntry{TableRiggerStackRecords, index}); err != nil {
		return fmt.Errorf("index update failed: %w", err)
	}
	return nil
}

// deleteNamespaceRiggerStackRecordsTxn deletes the records of the stacks of
// a namespace that is being deleted: their releases are gone already, as
// the namespace keeps them.
func deleteNamespaceRiggerStackRecordsTxn(txn *txn, index uint64, namespace string) error {
	iter, err := txn.Get(TableRiggerStackRecords, indexNamespace, namespace)
	if err != nil {
		return fmt.Errorf("stack records lookup failed: %w", err)
	}

	var records []*structs.RiggerStackRecord
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		records = append(records, raw.(*structs.RiggerStackRecord))
	}

	for _, rec := range records {
		if err := txn.Delete(TableRiggerStackRecords, rec); err != nil {
			return fmt.Errorf("stack record deletion failed: %w", err)
		}
	}
	if len(records) == 0 {
		return nil
	}
	return touchRiggerStackRecordsTxn(txn, index)
}

// RiggerStackRecordRestore restores the record of a stack from a snapshot.
func (r *StateRestore) RiggerStackRecordRestore(rec *structs.RiggerStackRecord) error {
	if err := r.txn.Insert(TableRiggerStackRecords, rec); err != nil {
		return fmt.Errorf("stack record insert failed: %w", err)
	}
	return nil
}

// riggerStackEventFromChange returns the event of a change of the record of
// a stack, in the namespace of the stack and keyed by its name.
func riggerStackEventFromChange(change memdb.Change) (structs.Event, bool) {
	eventType := structs.TypeRiggerStackRecorded
	obj := change.After
	if change.Deleted() {
		eventType = structs.TypeRiggerStackRecordDeleted
		obj = change.Before
	}

	rec, ok := obj.(*structs.RiggerStackRecord)
	if !ok || rec == nil {
		return structs.Event{}, false
	}

	return structs.Event{
		Topic:     structs.TopicRiggerStack,
		Type:      eventType,
		Key:       rec.Stack,
		Namespace: rec.Namespace,
		Payload:   &structs.RiggerStackEvent{Record: riggerStackRecordIn(rec)},
	}, true
}

// riggerStackRecordIn is the record with only the releases and secrets in
// the namespace of its stack, for an event of the stack, which a token sees
// with rights in that namespace alone.
func riggerStackRecordIn(rec *structs.RiggerStackRecord) *structs.RiggerStackRecord {
	out := rec.Copy()
	out.Releases = slices.DeleteFunc(out.Releases, func(r structs.RiggerStackRelease) bool { return r.Namespace != rec.Namespace })
	out.Secrets = slices.DeleteFunc(out.Secrets, func(s structs.RiggerStackSecret) bool { return s.Namespace != rec.Namespace })

	return out
}

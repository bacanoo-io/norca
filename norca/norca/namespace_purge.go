// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// checkNamespaceDelete returns the error of the deletion of the namespaces that
// something still keeps. The state store checks the same again when it deletes
// them: what is written until then keeps its namespace too.
func checkNamespaceDelete(store *state.StateStore, args *structs.NamespaceDeleteRequest) error {
	contents := make([]*structs.NamespaceContents, 0, len(args.Namespaces))
	for _, ns := range args.Namespaces {
		c, err := store.NamespaceContents(nil, ns)
		if err != nil {
			return err
		}
		contents = append(contents, c)
	}
	return structs.CheckNamespaceDelete(contents, args.PurgeSecrets)
}

// purgeDelete deletes the namespaces with their secrets and secret engines. The
// caller has checked the management token, which includes the right to destroy each
// of them. The credentials that the engines made live at their targets, out of the
// state, so the revocations are sent there before the engines, which are the only
// ones that know of them, are deleted. An engine whose backend can't be reached
// keeps the namespace.
func (n *Namespace) purgeDelete(args *structs.NamespaceDeleteRequest) (uint64, error) {
	engines, err := namespaceSecretEngines(n.srv.State(), args.Namespaces)
	if err != nil {
		return 0, err
	}
	// In the order of the engines, which two deletions share.
	for _, engine := range engines {
		lock := n.srv.secrets.engineLock(engine.Namespace, engine.Name)
		lock.Lock()
		defer lock.Unlock()
	}

	for range secretEngineDeleteAttempts {
		var index uint64
		index, err = n.purgeDeleteOnce(args)
		if !errors.Is(err, structs.ErrSecretEngineLeasesChanged) {
			return index, err
		}
	}
	return 0, structs.NewErrRPCCoded(http.StatusConflict,
		"the leases of the secret engines keep changing; try again")
}

func (n *Namespace) purgeDeleteOnce(args *structs.NamespaceDeleteRequest) (uint64, error) {
	snap, err := n.srv.State().Snapshot()
	if err != nil {
		return 0, err
	}
	if args.LeasesIndex, err = snap.LatestIndex(); err != nil {
		return 0, err
	}
	if err := checkNamespaceDelete(&snap.StateStore, args); err != nil {
		return 0, err
	}
	engines, err := namespaceSecretEngines(&snap.StateStore, args.Namespaces)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	for _, engine := range engines {
		revoked, err := secretEngineRevocations(&snap.StateStore, engine.Namespace, engine.Name, now)
		if err != nil {
			return 0, err
		}
		if err := n.srv.secretEngineSendRevocations(engine, revoked); err != nil {
			return 0, structs.NewErrRPCCodedf(http.StatusBadGateway,
				"namespace %q can't be deleted: %s; when the backend is gone for good, delete the engine first with "+
					"\"norca secret engine delete -namespace %s -force %s\"",
				engine.Namespace, rpcErrorMessage(err), engine.Namespace, engine.Name)
		}
	}

	// No secret is written until the deletion is done, so each secret that it
	// takes has its audit records.
	n.srv.secrets.writeLock.Lock()
	defer n.srv.secrets.writeLock.Unlock()
	records, err := n.purgeRecords(args, engines)
	if err != nil {
		return 0, err
	}
	for _, rec := range records {
		if err := n.srv.secretAudit(rec, false); err != nil {
			return 0, err
		}
	}
	_, index, err := n.srv.raftApply(structs.NamespaceDeleteRequestType, args)
	var auditErr error
	for _, rec := range records {
		rec.Result = secretAccessResult(err)
		if err != nil {
			rec.Error = err.Error()
		}
		if err := n.srv.secretAudit(rec, true); err != nil && auditErr == nil {
			auditErr = err
		}
	}
	if err != nil {
		return 0, err
	}
	return index, auditErr
}

// purgeRecords returns the audit records that the single deletions of the secrets
// and of the engines would write.
func (n *Namespace) purgeRecords(args *structs.NamespaceDeleteRequest, engines []*structs.SecretEngine) ([]*structs.SecretAccessEvent, error) {
	secret := NewSecretEndpoint(n.srv, n.ctx)
	var records []*structs.SecretAccessEvent
	for _, ns := range args.Namespaces {
		iter, err := n.srv.State().SecretsByNamespacePrefix(nil, ns, "")
		if err != nil {
			return nil, err
		}
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			records = append(records, secret.auditRecord(args.GetIdentity(), structs.SecretOpDestroy, ns, raw.(*structs.Secret).Path))
		}
	}
	for _, engine := range engines {
		rec := secret.auditRecord(args.GetIdentity(), structs.SecretOpEngineDelete, engine.Namespace, secretEnginePath(engine.Name))
		rec.Engine = engine.Name
		records = append(records, rec)
	}
	return records, nil
}

// namespaceSecretEngines returns the engines of the namespaces in a fixed order.
func namespaceSecretEngines(store *state.StateStore, namespaces []string) ([]*structs.SecretEngine, error) {
	var engines []*structs.SecretEngine
	for _, ns := range slices.Compact(slices.Sorted(slices.Values(namespaces))) {
		iter, err := store.SecretEnginesByNamespacePrefix(nil, ns, "")
		if err != nil {
			return nil, fmt.Errorf("namespace %q: %w", ns, err)
		}
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			engines = append(engines, raw.(*structs.SecretEngine))
		}
	}
	return engines, nil
}

// rpcErrorMessage returns the text of an error without the code of a coded one.
func rpcErrorMessage(err error) string {
	if _, msg, ok := structs.CodeFromRPCCodedErr(err); ok {
		return msg
	}
	return strings.TrimSpace(err.Error())
}

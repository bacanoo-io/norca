// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/nats-io/nats.go/jetstream"
)

// maxBackupRestoreItems bounds the items of a single restore request.
const maxBackupRestoreItems = 100

// Restore restores objects from a backup. The selective mode re-creates
// each item with the normal write RPC on behalf of the caller, so the
// caller's namespace permissions, the admission chain and the quotas apply,
// and every restored job becomes a new, traceable version. The full mode
// previews a full region restore, or creates a pending request that a
// second administrator approves with ApproveRestore.
func (b *Backup) Restore(args *structs.BackupRestoreRequest, reply *structs.BackupRestoreResponse) (retErr error) {
	authErr := b.srv.Authenticate(b.ctx, args)
	if done, err := b.srv.forward("Backup.Restore", args, args, reply); done {
		return err
	}
	defer b.srv.auditCall("Backup.Restore", args).done(&retErr)
	b.srv.MeasureRPCRate("backup", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "backup", "restore"}, time.Now())

	aclObj, err := b.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if !aclObj.AllowBackupRead() {
		return structs.ErrPermissionDenied
	}
	if err := b.checkVersion(); err != nil {
		return err
	}

	switch args.Mode {
	case "", structs.BackupRestoreModeSelective:
	case structs.BackupRestoreModeFull:
		return b.requestFullRestore(args, reply)
	default:
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid restore mode %q", args.Mode)
	}
	if len(args.Items) == 0 {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "must specify at least one item to restore")
	}
	if len(args.Items) > maxBackupRestoreItems {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "at most %d items can be restored at once", maxBackupRestoreItems)
	}
	for _, item := range args.Items {
		if err := validateBackupRestoreItem(item); err != nil {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
		}
	}

	orderBackupRestoreItems(args.Items)

	ctx, cancel := b.backupContext()
	defer cancel()
	loaded, err := b.load(ctx, args.ID, args.Destination, args.AgeIdentity)
	if err != nil {
		return err
	}

	reply.Warnings = backup.RestoreWarnings(loaded.Record)

	var keyring *Encrypter
	if loaded.Keys != nil {
		if keyring, err = newBackupKeyring(loaded.Keys); err != nil {
			return err
		}
	}

	var record *structs.BackupRestore
	if !args.DryRun {
		record = &structs.BackupRestore{
			ID:          uuid.Generate(),
			BackupID:    loaded.Record.ID,
			Mode:        structs.BackupRestoreModeSelective,
			Items:       args.Items,
			Status:      structs.BackupRestoreStatusRunning,
			RequestedBy: args.GetIdentity().String(),
			CreateTime:  time.Now().UTC(),
			ModifyTime:  time.Now().UTC(),
		}
		if _, err := b.writeRestoreRecord(record); err != nil {
			return err
		}
	}

	r := &backupRestorer{b: b, args: args, loaded: loaded, keyring: keyring}
	var failed int
	for _, item := range args.Items {
		result := r.restore(item)
		if result.Error != "" {
			failed++
		}
		reply.Results = append(reply.Results, result)
	}

	if record != nil {
		record = record.Copy()
		record.Results = reply.Results
		record.ModifyTime = time.Now().UTC()
		record.Status = structs.BackupRestoreStatusComplete
		if failed > 0 {
			record.Status = structs.BackupRestoreStatusFailed
			record.StatusDescription = backupRestoreFailedDescription(failed, len(args.Items))
		}
		index, err := b.writeRestoreRecord(record)
		if err != nil {
			return err
		}
		reply.Restore = record
		reply.Index = index
	}
	return nil
}

func (b *Backup) writeRestoreRecord(record *structs.BackupRestore) (uint64, error) {
	_, index, err := b.srv.raftApply(structs.BackupRestoreUpsertRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.BackupRestoreUpsertRequest{Restores: []*structs.BackupRestore{record}})
	return index, err
}

func validateBackupRestoreItem(item *structs.BackupRestoreItem) error {
	if item == nil {
		return fmt.Errorf("empty restore item")
	}
	if item.ID == "" {
		return fmt.Errorf("restore item of type %q has no ID", item.Type)
	}
	switch item.Type {
	case structs.BackupRestoreItemJob, structs.BackupRestoreItemVariable, structs.BackupRestoreItemSecret,
		structs.BackupRestoreItemNetworkPolicy, structs.BackupRestoreItemServiceIntention,
		structs.BackupRestoreItemExternalService, structs.BackupRestoreItemCustomObject:
		if item.Namespace == "" {
			item.Namespace = structs.DefaultNamespace
		}
	case structs.BackupRestoreItemNamespace, structs.BackupRestoreItemACLPolicy, structs.BackupRestoreItemACLRole,
		structs.BackupRestoreItemQuota, structs.BackupRestoreItemAdmissionPolicy,
		structs.BackupRestoreItemAdminNetworkPolicy:
	case structs.BackupRestoreItemConsulKV:
		item.Namespace = consulKVNamespace(item.Namespace)
	default:
		return fmt.Errorf("invalid restore item type %q", item.Type)
	}
	if item.Version != nil && item.Type != structs.BackupRestoreItemJob && item.Type != structs.BackupRestoreItemSecret {
		return fmt.Errorf("a version can only be restored for jobs and secrets")
	}
	if item.WithMetadata && item.Type != structs.BackupRestoreItemSecret {
		return fmt.Errorf("the metadata option is only used for secrets")
	}
	if item.CheckIndex != nil && item.Type != structs.BackupRestoreItemVariable && item.Type != structs.BackupRestoreItemSecret &&
		item.Type != structs.BackupRestoreItemConsulKV {
		return fmt.Errorf("a check index can only be given for Variables, secrets and Consul KV keys")
	}
	return nil
}

// backupRestorer restores the items of a request.
type backupRestorer struct {
	b       *Backup
	args    *structs.BackupRestoreRequest
	loaded  *backup.Loaded
	keyring *Encrypter
}

// writeRequest returns the write request of an inner RPC, made with the
// caller's token so the caller's permissions apply.
func (r *backupRestorer) writeRequest(namespace string) structs.WriteRequest {
	return structs.WriteRequest{
		Region:    r.b.srv.Region(),
		Namespace: namespace,
		AuthToken: r.args.AuthToken,
	}
}

// allowItem reports whether the caller has the right the write endpoint of
// the item's type asks for first. It is checked before the item is looked
// up, in the backup or in the current state: the preview of a restore (what
// exists, its version and modify index, the number of keys of a Variable)
// would otherwise be given for backup read alone, and a dry run never
// reaches the endpoint that checks the right. The endpoint still makes its
// full check when the item is written.
func (r *backupRestorer) allowItem(item *structs.BackupRestoreItem) (bool, error) {
	aclObj, err := r.b.srv.ResolveACL(r.args)
	if err != nil {
		return false, err
	}
	if aclObj == nil {
		return true, nil // ACLs are off
	}
	ns := item.Namespace
	switch item.Type {
	case structs.BackupRestoreItemJob:
		return aclObj.AllowNsOp(ns, acl.NamespaceCapabilitySubmitJob), nil
	case structs.BackupRestoreItemVariable:
		return aclObj.AllowVariableOperation(ns, item.ID, acl.VariablesCapabilityWrite, nil), nil
	case structs.BackupRestoreItemSecret:
		// restoreSecret checks first, and records the refusal in the audit
		// log of the secrets.
		return true, nil
	case structs.BackupRestoreItemConsulKV:
		path, id := splitConsulKVItemID(item.ID)
		return aclObj.AllowVariableOperation(ns, consulkv.ACLPath(path, id), acl.VariablesCapabilityWrite, nil), nil
	case structs.BackupRestoreItemNamespace, structs.BackupRestoreItemACLPolicy, structs.BackupRestoreItemACLRole:
		return aclObj.IsManagement(), nil
	case structs.BackupRestoreItemQuota:
		return aclObj.AllowQuotaWrite(), nil
	case structs.BackupRestoreItemAdmissionPolicy:
		return aclObj.AllowAdmissionWrite(), nil
	case structs.BackupRestoreItemNetworkPolicy:
		return aclObj.AllowNetworkPolicyWrite(ns), nil
	case structs.BackupRestoreItemAdminNetworkPolicy:
		return allowNetworkPolicyOperator(aclObj, true), nil
	case structs.BackupRestoreItemServiceIntention:
		return aclObj.AllowNsOp(ns, acl.NamespaceCapabilityWriteIntention), nil
	case structs.BackupRestoreItemExternalService:
		return aclObj.AllowNsOp(ns, acl.NamespaceCapabilityRegisterExternalService), nil
	case structs.BackupRestoreItemCustomObject:
		parts := strings.SplitN(item.ID, "/", 3)
		if len(parts) != 3 {
			return true, nil // restoreCustomObject reports the invalid ID
		}
		kind, err := r.b.srv.State().ObjectKindByName(nil, parts[0], parts[1])
		if err != nil {
			return false, err
		}
		if kind != nil {
			ns = objectACLNamespace(kind, ns)
		}
		return aclObj.AllowObjectOperation(ns, structs.ObjectKindRef(parts[0], parts[1]), acl.ObjectCapabilityWrite), nil
	}
	return true, nil
}

// backupRestoreItemReadable reports whether a caller may see an item of a
// restore record: the read rules of Backup.Contents for the item's type
// (review finding SRV-9). An item of an unknown type, or a custom object of
// a kind that no longer exists, needs a management token.
func backupRestoreItemReadable(store *state.StateStore, aclObj *acl.ACL, item *structs.BackupRestoreItem) (bool, error) {
	if aclObj == nil || aclObj.IsManagement() {
		return true, nil
	}
	if item == nil {
		return false, nil
	}
	ns := item.Namespace
	if ns == "" {
		ns = structs.DefaultNamespace
	}
	switch item.Type {
	case structs.BackupRestoreItemJob, structs.BackupRestoreItemServiceIntention, structs.BackupRestoreItemExternalService:
		return aclObj.AllowNsOp(ns, acl.NamespaceCapabilityReadJob), nil
	case structs.BackupRestoreItemVariable:
		return aclObj.AllowVariableOperation(ns, item.ID, acl.VariablesCapabilityList, nil), nil
	case structs.BackupRestoreItemSecret:
		return aclObj.AllowSecretOperation(ns, item.ID, acl.NamespaceCapabilityListSecrets), nil
	case structs.BackupRestoreItemConsulKV:
		path, key := splitConsulKVItemID(item.ID)
		return aclObj.AllowVariableOperation(consulKVNamespace(item.Namespace),
			consulkv.ACLPath(path, key), acl.VariablesCapabilityList, nil), nil
	case structs.BackupRestoreItemNamespace:
		return aclObj.AllowNamespace(item.ID), nil
	case structs.BackupRestoreItemQuota:
		return aclObj.AllowQuotaRead(), nil
	case structs.BackupRestoreItemAdmissionPolicy:
		return aclObj.AllowAdmissionRead(), nil
	case structs.BackupRestoreItemNetworkPolicy:
		return aclObj.AllowNetworkPolicyRead(ns), nil
	case structs.BackupRestoreItemAdminNetworkPolicy:
		return aclObj.AllowOperatorRead(), nil
	case structs.BackupRestoreItemCustomObject:
		parts := strings.SplitN(item.ID, "/", 3)
		if len(parts) != 3 {
			return false, nil
		}
		kind, err := store.ObjectKindByName(nil, parts[0], parts[1])
		if err != nil || kind == nil {
			return false, err
		}
		return customObjectReadable(aclObj, kind, &structs.CustomObject{Namespace: ns}), nil
	}
	// ACL policies and roles, as in Backup.Contents.
	return false, nil
}

// backupRestoreForReader returns a restore record as the caller may read it
// (review finding SRV-9): a caller without a management token gets the
// items and results it may read (backupRestoreItemReadable), and no changed
// objects of a full restore preview, which are computed without a filter.
// The record in the state is not changed.
func backupRestoreForReader(store *state.StateStore, aclObj *acl.ACL, record *structs.BackupRestore) (*structs.BackupRestore, error) {
	if record == nil || aclObj == nil || aclObj.IsManagement() {
		return record, nil
	}
	out := record.Copy()
	if out.Preview != nil {
		preview := *out.Preview
		preview.Objects = nil
		out.Preview = &preview
	}
	out.Items = out.Items[:0]
	for _, item := range record.Items {
		ok, err := backupRestoreItemReadable(store, aclObj, item)
		if err != nil {
			return nil, err
		}
		if ok {
			out.Items = append(out.Items, item)
		}
	}
	out.Results = out.Results[:0]
	failed := 0
	for _, res := range record.Results {
		if res == nil {
			continue
		}
		ok, err := backupRestoreItemReadable(store, aclObj, res.Item)
		if err != nil {
			return nil, err
		}
		if ok {
			out.Results = append(out.Results, res)
			if res.Error != "" {
				failed++
			}
		}
	}
	// The status of a failed selective restore counts the items the caller
	// sees, not all of them (review finding SEC-30).
	if out.Mode == structs.BackupRestoreModeSelective && out.Status == structs.BackupRestoreStatusFailed {
		out.StatusDescription = backupRestoreFailedDescription(failed, len(out.Items))
	}
	return out, nil
}

// backupRestoreFailedDescription is the status description of a selective
// restore with failed items.
func backupRestoreFailedDescription(failed, items int) string {
	return fmt.Sprintf("%d of %d items failed", failed, items)
}

func (r *backupRestorer) restore(item *structs.BackupRestoreItem) *structs.BackupRestoreItemResult {
	result := &structs.BackupRestoreItemResult{Item: item}
	allowed, err := r.allowItem(item)
	switch {
	case err != nil:
		result.Error = err.Error()
		return result
	case !allowed:
		result.Error = structs.ErrPermissionDenied.Error()
		return result
	}
	switch item.Type {
	case structs.BackupRestoreItemJob:
		err = r.restoreJob(item, result)
	case structs.BackupRestoreItemVariable:
		err = r.restoreVariable(item, result)
	case structs.BackupRestoreItemSecret:
		err = r.restoreSecret(item, result)
	case structs.BackupRestoreItemNamespace:
		err = r.restoreNamespace(item, result)
	case structs.BackupRestoreItemACLPolicy:
		err = r.restoreACLPolicy(item, result)
	case structs.BackupRestoreItemACLRole:
		err = r.restoreACLRole(item, result)
	case structs.BackupRestoreItemConsulKV:
		err = r.restoreConsulKV(item, result)
	case structs.BackupRestoreItemQuota:
		err = r.restoreQuota(item, result)
	case structs.BackupRestoreItemAdmissionPolicy:
		err = r.restoreAdmissionPolicy(item, result)
	case structs.BackupRestoreItemNetworkPolicy:
		err = r.restoreNetworkPolicy(item, result)
	case structs.BackupRestoreItemAdminNetworkPolicy:
		err = r.restoreAdminNetworkPolicy(item, result)
	case structs.BackupRestoreItemServiceIntention:
		err = r.restoreServiceIntention(item, result)
	case structs.BackupRestoreItemExternalService:
		err = r.restoreExternalService(item, result)
	case structs.BackupRestoreItemCustomObject:
		err = r.restoreCustomObject(item, result)
	}
	if err != nil {
		result.Error = withoutStatus(err).Error()
	}
	return result
}

func (r *backupRestorer) restoreJob(item *structs.BackupRestoreItem, result *structs.BackupRestoreItemResult) error {
	store := r.loaded.State
	var job *structs.Job
	var err error
	if item.Version != nil {
		job, err = store.JobByIDAndVersion(nil, item.Namespace, item.ID, *item.Version)
	} else {
		job, err = store.JobByID(nil, item.Namespace, item.ID)
	}
	if err != nil {
		return err
	}
	if job == nil {
		if item.Version != nil {
			return fmt.Errorf("job %q version %d not found in the backup", item.ID, *item.Version)
		}
		return fmt.Errorf("job %q not found in the backup", item.ID)
	}

	current, err := r.b.srv.State().JobByID(nil, item.Namespace, item.ID)
	if err != nil {
		return err
	}
	if current == nil {
		result.Action = "create"
		result.Description = fmt.Sprintf("re-create job %q from version %d of the backup", item.ID, job.Version)
	} else {
		result.Action = "update"
		result.CurrentIndex = current.JobModifyIndex
		result.Description = fmt.Sprintf("register version %d of the backup as a new version of job %q (current version %d)",
			job.Version, item.ID, current.Version)
	}
	job = job.Copy()
	leftOut, err := r.leaveOutOldVMDigests(job)
	if err != nil {
		return err
	}
	for _, text := range leftOut {
		result.Description += "; " + text
	}
	if r.args.DryRun {
		return nil
	}

	req := &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: r.writeRequest(item.Namespace),
	}
	var resp structs.JobRegisterResponse
	if err := r.b.srv.RPC("Job.Register", req, &resp); err != nil {
		return err
	}
	result.Index = resp.JobModifyIndex
	if resp.Warnings != "" {
		result.Description += "; warnings: " + strings.TrimSpace(resp.Warnings)
	}
	return nil
}

// leaveOutOldVMDigests takes the digest of an image out of the job where Job.Register
// would refuse it, because the source has another image with the name by now. The servers
// fill in the digest of that one. It returns a text for each such VM. All else that is
// wrong with an image stays, and Job.Register says it.
func (r *backupRestorer) leaveOutOldVMDigests(job *structs.Job) (texts []string, err error) {
	if !jobHasVM(job) {
		return nil, nil
	}
	snap, err := r.b.srv.State().Snapshot()
	if err != nil {
		return nil, err
	}
	isStored := storedVMImages(snap, job)
	for _, tg := range job.TaskGroups {
		for _, task := range tg.Tasks {
			if !isVMTask(task) {
				continue
			}
			config, err := structs.ParseVMTaskConfig(task.Config)
			if err != nil {
				continue
			}
			if _, err := checkVMImage(snap, job, config, isStored); !errors.Is(err, errOldVMImageDigest) {
				continue
			}
			delete(task.Config, "image_digest")
			texts = append(texts, vmError(tg.Name, task.Name, fmt.Errorf("the source has another image with the name %q now: "+
				"config.image_digest is left out, and the servers fill in the digest of today", config.Image)).Error())
		}
	}
	return texts, nil
}

func (r *backupRestorer) restoreVariable(item *structs.BackupRestoreItem, result *structs.BackupRestoreItemResult) error {
	encrypted, err := r.loaded.State.GetVariable(nil, item.Namespace, item.ID)
	if err != nil {
		return err
	}
	if encrypted == nil {
		return fmt.Errorf("variable %q not found in the backup", item.ID)
	}

	// Decrypt with the backup's own keyring; fall back to the current one,
	// which still holds the keys that were not removed since.
	var items structs.VariableItems
	if r.keyring != nil {
		items, err = decryptBackupVariable(r.keyring, encrypted)
	}
	if r.keyring == nil || err != nil {
		items, err = decryptBackupVariable(r.b.srv.encrypter, encrypted)
	}
	if err != nil {
		return fmt.Errorf("failed to decrypt variable %q: %v", item.ID, err)
	}

	current, err := r.b.srv.State().GetVariable(nil, item.Namespace, item.ID)
	if err != nil {
		return err
	}
	checkIndex := uint64(0)
	if item.CheckIndex != nil {
		checkIndex = *item.CheckIndex
	}
	if current == nil {
		result.Action = "create"
		result.Description = fmt.Sprintf("re-create variable %q (%d keys)", item.ID, len(items))
	} else {
		result.Action = "update"
		result.CurrentIndex = current.ModifyIndex
		result.Description = fmt.Sprintf("overwrite variable %q (%d keys) at modify index %d", item.ID, len(items), current.ModifyIndex)
		if item.CheckIndex == nil {
			msg := fmt.Sprintf("variable %q exists (modify index %d); give that check index to overwrite it",
				item.ID, current.ModifyIndex)
			if r.args.DryRun {
				result.Description += "; " + msg
				return nil
			}
			return fmt.Errorf("%s", msg)
		}
	}
	if r.args.DryRun {
		return nil
	}

	req := &structs.VariablesApplyRequest{
		Op: structs.VarOpCAS,
		Var: &structs.VariableDecrypted{
			VariableMetadata: structs.VariableMetadata{
				Namespace:   item.Namespace,
				Path:        item.ID,
				ModifyIndex: checkIndex,
			},
			Items: items,
		},
		WriteRequest: r.writeRequest(item.Namespace),
	}
	var resp structs.VariablesApplyResponse
	if err := r.b.srv.RPC(structs.VariablesApplyRPCMethod, req, &resp); err != nil {
		return err
	}
	if !resp.IsOk() {
		if resp.Conflict != nil {
			return fmt.Errorf("variable %q was modified in the meantime (modify index %d)", item.ID, resp.Conflict.ModifyIndex)
		}
		if resp.Error != nil {
			return resp.Error
		}
		return fmt.Errorf("variable %q was not restored: %s", item.ID, resp.Result)
	}
	if resp.Output != nil {
		result.Index = resp.Output.ModifyIndex
	}
	return nil
}

func (r *backupRestorer) restoreNamespace(item *structs.BackupRestoreItem, result *structs.BackupRestoreItemResult) error {
	ns, err := r.loaded.State.NamespaceByName(nil, item.ID)
	if err != nil {
		return err
	}
	if ns == nil {
		return fmt.Errorf("namespace %q not found in the backup", item.ID)
	}
	if err := r.checkNamespaceQuota(ns); err != nil {
		return err
	}
	current, err := r.b.srv.State().NamespaceByName(nil, item.ID)
	if err != nil {
		return err
	}
	r.describe(result, "namespace", item.ID, current != nil, func() uint64 { return current.ModifyIndex })
	if r.args.DryRun {
		return nil
	}

	req := &structs.NamespaceUpsertRequest{
		Namespaces:   []*structs.Namespace{ns.Copy()},
		WriteRequest: r.writeRequest(""),
	}
	var resp structs.GenericResponse
	if err := r.b.srv.RPC("Namespace.UpsertNamespaces", req, &resp); err != nil {
		return err
	}
	result.Index = resp.Index
	return nil
}

func (r *backupRestorer) restoreACLPolicy(item *structs.BackupRestoreItem, result *structs.BackupRestoreItemResult) error {
	policy, err := r.loaded.State.ACLPolicyByName(nil, item.ID)
	if err != nil {
		return err
	}
	if policy == nil {
		return fmt.Errorf("ACL policy %q not found in the backup", item.ID)
	}
	current, err := r.b.srv.State().ACLPolicyByName(nil, item.ID)
	if err != nil {
		return err
	}
	r.describe(result, "ACL policy", item.ID, current != nil, func() uint64 { return current.ModifyIndex })
	if r.args.DryRun {
		return nil
	}

	restored := *policy
	req := &structs.ACLPolicyUpsertRequest{
		Policies:     []*structs.ACLPolicy{&restored},
		WriteRequest: r.writeRequest(""),
	}
	var resp structs.GenericResponse
	if err := r.b.srv.RPC(structs.ACLUpsertPoliciesRPCMethod, req, &resp); err != nil {
		return err
	}
	result.Index = resp.Index
	return nil
}

func (r *backupRestorer) restoreACLRole(item *structs.BackupRestoreItem, result *structs.BackupRestoreItemResult) error {
	role, err := r.loaded.State.GetACLRoleByName(nil, item.ID)
	if err != nil {
		return err
	}
	if role == nil {
		return fmt.Errorf("ACL role %q not found in the backup", item.ID)
	}
	current, err := r.b.srv.State().GetACLRoleByName(nil, item.ID)
	if err != nil {
		return err
	}
	r.describe(result, "ACL role", item.ID, current != nil, func() uint64 { return current.ModifyIndex })
	if r.args.DryRun {
		return nil
	}

	// An existing role is updated in place; a deleted one is created anew.
	restored := role.Copy()
	restored.ID = ""
	if current != nil {
		restored.ID = current.ID
	}
	req := &structs.ACLRolesUpsertRequest{
		ACLRoles:     []*structs.ACLRole{restored},
		WriteRequest: r.writeRequest(""),
	}
	var resp structs.ACLRolesUpsertResponse
	if err := r.b.srv.RPC(structs.ACLUpsertRolesRPCMethod, req, &resp); err != nil {
		return err
	}
	result.Index = resp.Index
	return nil
}

func (r *backupRestorer) describe(result *structs.BackupRestoreItemResult, kind, name string, exists bool, index func() uint64) {
	if exists {
		result.Action = "update"
		result.CurrentIndex = index()
		result.Description = fmt.Sprintf("overwrite %s %q with the backup", kind, name)
		return
	}
	result.Action = "create"
	result.Description = fmt.Sprintf("re-create %s %q from the backup", kind, name)
}

// restoreConsulKV writes a key of the Consul KV of the backup into the bucket
// of the system bus. Like a Variables entry, an existing key is only
// overwritten with its current revision as the check index. The caller needs
// the write capability of the Variables path of the key.
func (r *backupRestorer) restoreConsulKV(item *structs.BackupRestoreItem, result *structs.BackupRestoreItemResult) error {
	path, id := splitConsulKVItemID(item.ID)
	entry := r.loaded.ConsulKV.Entry(item.Namespace, path, id)
	if entry == nil {
		return fmt.Errorf("Consul KV key %q not found in the backup", item.ID)
	}
	aclObj, err := r.b.srv.ResolveACL(r.args)
	if err != nil {
		return err
	}
	if aclObj != nil && !aclObj.AllowVariableOperation(item.Namespace,
		consulkv.ACLPath(path, id), acl.VariablesCapabilityWrite, nil) {
		return structs.ErrPermissionDenied
	}

	ctx, cancel := context.WithTimeout(r.b.srv.shutdownCtx, 30*time.Second)
	defer cancel()
	kv, done, err := r.b.srv.consulKVBucket(ctx)
	if err != nil {
		return err
	}
	defer done()
	if kv == nil {
		return fmt.Errorf("the system bus has no Consul KV bucket")
	}
	key, err := consulkv.NATSKey(kv, consulkv.ScopePrefix(entry.Namespace, entry.Path), entry.Key)
	if err != nil {
		return fmt.Errorf("Consul KV key %.100q: %w", item.ID, err)
	}
	// The value of the backup is sealed with a root key of its time: opened
	// with the keyring of the backup or the one of the server, and sealed
	// with the active key.
	value, err := openConsulKVWith(key, entry.Value, r.keyring, r.b.srv.encrypter)
	if err != nil {
		return fmt.Errorf("Consul KV key %q: %w", item.ID, err)
	}
	current, err := kv.Get(ctx, key)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		current = nil
	case err != nil:
		return err
	}
	if current == nil {
		result.Action = "create"
		result.Description = fmt.Sprintf("re-create Consul KV key %q (%d bytes)", item.ID, len(value))
	} else {
		result.Action = "update"
		result.CurrentIndex = current.Revision()
		result.Description = fmt.Sprintf("overwrite Consul KV key %q (%d bytes) at revision %d", item.ID, len(value), current.Revision())
		if item.CheckIndex == nil || *item.CheckIndex == 0 {
			msg := fmt.Sprintf("Consul KV key %q exists (revision %d); give that check index to overwrite it", item.ID, current.Revision())
			if r.args.DryRun {
				result.Description += "; " + msg
				return nil
			}
			return fmt.Errorf("%s", msg)
		}
	}
	if r.args.DryRun {
		return nil
	}
	sealed, err := r.b.srv.encrypter.sealConsulKV(key, value)
	if err != nil {
		return fmt.Errorf("encrypting Consul KV key %q: %w", item.ID, err)
	}
	var revision uint64
	if current == nil {
		revision, err = kv.Create(ctx, key, sealed)
	} else {
		revision, err = kv.Update(ctx, key, sealed, *item.CheckIndex)
	}
	if err != nil {
		return fmt.Errorf("Consul KV key %q was not restored: %w", item.ID, err)
	}
	result.Index = revision
	r.b.srv.publishConsulKVEvent(structs.TypeConsulKVKeySet, entry.Namespace, entry.Path, entry.Key, revision)
	return nil
}

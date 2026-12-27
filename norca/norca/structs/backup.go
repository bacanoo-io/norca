// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"slices"
	"time"
)

const (
	// TopicBackup is the event stream topic of scheduled and manual backups
	// and of restores from them.
	TopicBackup Topic = "Backup"

	TypeBackupCompleted        = "BackupCompleted"
	TypeBackupFailed           = "BackupFailed"
	TypeBackupUpdated          = "BackupUpdated"
	TypeBackupDeleted          = "BackupDeleted"
	TypeBackupRestoreRequested = "BackupRestoreRequested"
	TypeBackupRestoreApproved  = "BackupRestoreApproved"
	TypeBackupRestoreStarted   = "BackupRestoreStarted"
	TypeBackupRestoreFinished  = "BackupRestoreFinished"
	TypeBackupRestoreRejected  = "BackupRestoreRejected"
)

const (
	// BackupTriggerSchedule and BackupTriggerManual tell what started a
	// backup. BackupTriggerPreRestore is the automatic, pinned backup taken
	// before a full restore.
	BackupTriggerSchedule   = "schedule"
	BackupTriggerManual     = "manual"
	BackupTriggerPreRestore = "pre-restore"

	// BackupStatusComplete means the backup was verified on every
	// destination, BackupStatusPartial on at least one of them, or that it
	// lacks a key that the state needs (MissingKeys), and
	// BackupStatusFailed on none.
	BackupStatusComplete = "complete"
	BackupStatusPartial  = "partial"
	BackupStatusFailed   = "failed"

	// BackupStatusDeleting is written before the objects of a backup are deleted: from
	// then on it is no backup any more, and the deletion is finished when it was stopped.
	BackupStatusDeleting = "deleting"

	// Statuses of a backup on a single destination.
	BackupDestinationStatusVerified = "verified"
	BackupDestinationStatusFailed   = "failed"

	// Names of the objects of a backup.
	BackupObjectState    = "state"
	BackupObjectKeyring  = "keyring"
	BackupObjectManifest = "manifest"

	// BackupObjectSecretStoreKey (Norca) is the key of the secret store
	// core, written next to the keyring object and encrypted the same way,
	// so a restore can re-wrap it with the seals of the target region.
	BackupObjectSecretStoreKey = "secret_store_key"

	// BackupObjectConsulKV (Norca) is the key-value bucket of the Consul KV
	// on the system bus, exported as JSON and encrypted like the state.
	BackupObjectConsulKV = "consul_kv"
)

// Content types of a backup that can be browsed and compared.
const (
	BackupContentNamespaces  = "namespaces"
	BackupContentJobs        = "jobs"
	BackupContentJobVersions = "job-versions"
	BackupContentVariables   = "variables"
	BackupContentACLPolicies = "acl-policies"
	BackupContentACLRoles    = "acl-roles"
	BackupContentDeployments = "deployments"
	BackupContentAllocations = "allocations"

	// BackupContentSecrets are the secrets of the built-in secret store:
	// paths, metadata and value hashes, never values.
	BackupContentSecrets = "secrets"

	// BackupContentConsulKV are the keys of the Consul KV bucket of the
	// system bus (Norca): keys, sizes and value hashes, never values.
	BackupContentConsulKV = "consul-kv"

	// The configuration of the Norca features and the rest of the ACL state:
	// names and descriptions, never tokens, credentials or specifications.
	BackupContentQuotas               = "quotas"
	BackupContentAdmissionPolicies    = "admission-policies"
	BackupContentNetworkPolicies      = "network-policies"
	BackupContentAdminNetworkPolicies = "admin-network-policies"
	BackupContentServiceIntentions    = "service-intentions"
	BackupContentExternalServices     = "external-services"
	BackupContentObjectKinds          = "object-kinds"
	BackupContentCustomObjects        = "custom-objects"
	BackupContentSecretEngines        = "secret-engines"
	BackupContentSecretLeases         = "secret-leases"
	BackupContentACLTokens            = "acl-tokens"
	BackupContentACLAuthMethods       = "acl-auth-methods"
	BackupContentACLBindingRules      = "acl-binding-rules"
	BackupContentNodePools            = "node-pools"
)

// BackupContentTypes are the content types in display order.
var BackupContentTypes = []string{
	BackupContentNamespaces,
	BackupContentJobs,
	BackupContentJobVersions,
	BackupContentVariables,
	BackupContentSecrets,
	BackupContentACLPolicies,
	BackupContentACLRoles,
	BackupContentACLTokens,
	BackupContentACLAuthMethods,
	BackupContentACLBindingRules,
	BackupContentQuotas,
	BackupContentAdmissionPolicies,
	BackupContentNetworkPolicies,
	BackupContentAdminNetworkPolicies,
	BackupContentServiceIntentions,
	BackupContentExternalServices,
	BackupContentObjectKinds,
	BackupContentCustomObjects,
	BackupContentSecretEngines,
	BackupContentNodePools,
	BackupContentConsulKV,
	BackupContentSecretLeases,
	BackupContentDeployments,
	BackupContentAllocations,
}

// Restore modes, statuses and item types.
const (
	BackupRestoreModeSelective = "selective"
	BackupRestoreModeFull      = "full"

	// BackupRestoreStatusPending, Approved, Rejected and Expired are used by
	// restores that need a second approval (full restore).
	BackupRestoreStatusPending  = "pending"
	BackupRestoreStatusApproved = "approved"
	BackupRestoreStatusRejected = "rejected"
	BackupRestoreStatusExpired  = "expired"
	BackupRestoreStatusRunning  = "running"
	BackupRestoreStatusComplete = "complete"
	BackupRestoreStatusFailed   = "failed"

	BackupRestoreItemJob       = "job"
	BackupRestoreItemVariable  = "variable"
	BackupRestoreItemNamespace = "namespace"
	BackupRestoreItemACLPolicy = "acl-policy"
	BackupRestoreItemACLRole   = "acl-role"
	BackupRestoreItemSecret    = "secret"

	// BackupRestoreItemConsulKV is a key of the Consul KV bucket of the
	// system bus (Norca).
	BackupRestoreItemConsulKV = "consul-kv"

	// The configuration of the Norca features. Custom objects are named
	// "<group>/<kind>/<name>", service intentions
	// "<source namespace>/<source> -> <destination>".
	BackupRestoreItemQuota              = "quota"
	BackupRestoreItemAdmissionPolicy    = "admission-policy"
	BackupRestoreItemNetworkPolicy      = "network-policy"
	BackupRestoreItemAdminNetworkPolicy = "admin-network-policy"
	BackupRestoreItemServiceIntention   = "service-intention"
	BackupRestoreItemExternalService    = "external-service"
	BackupRestoreItemCustomObject       = "custom-object"
)

// BackupRecord describes a backup of the Raft state (and the keyring) of a
// region, stored in one or more S3 destinations. The records are kept in the
// backup_status table, so every server and the UI can list the backups
// without reaching the stores.
type BackupRecord struct {
	// ID is the time of the backup and its Raft index, for example
	// 20261024T140000Z-1834567.
	ID string

	Region string

	// Trigger is "schedule", "manual" or "pre-restore".
	Trigger string

	// Status is "complete", "partial", "failed" or "deleting".
	Status            string
	StatusDescription string

	// Panicked says of a failed backup that the server panicked. The schedule goes on with
	// its next time then and not after the retry interval: the same would happen again.
	Panicked bool

	// StartedAt is when the backup started, CompletedAt when its last object
	// was verified (or it failed).
	StartedAt   time.Time
	CompletedAt time.Time

	// Versions of the server that took the backup.
	NorcaVersion string
	NomadVersion string

	RaftIndex uint64
	RaftTerm  uint64

	// TakenBy is the name of the server that took the backup: the leader,
	// or an observer (backup prefer_observer).
	TakenBy string

	// Path is the location of the backup objects relative to the prefix of
	// each destination, for example 2026/10/24/20261024T140000Z-1834567.
	Path string

	// Destinations is the outcome per destination.
	Destinations []*BackupDestinationStatus

	// KeyIDs are the IDs of the root keys in the keyring object.
	KeyIDs []string

	// MissingKeys are the keys that the state of the backup needs and that are not in it: the
	// server that took the backup did not have them.
	MissingKeys []*BackupMissingKey

	// Seals (Norca) are the keyring seals of the region when the backup
	// was taken, without key checks. The key of the secret store in the
	// state is wrapped by them: restoring it into a cluster requires one
	// of these seals (for shares, the unseal shares). The keyring object is
	// the age copy of the root keys and needs no seal.
	Seals []*SealInfo

	// Summary holds object counts only, never names or content.
	Summary map[string]int

	Labels map[string]string
	Pinned bool

	// SignedBy is the ID of the key that signed the manifests of the backup. For a backup
	// that was read from a store it is set only when that was checked.
	SignedBy string

	CreateIndex uint64
	ModifyIndex uint64
}

// BackupMissingKey is a key that a backup lacks.
type BackupMissingKey struct {
	// KeyID is the ID of a root key, or BackupObjectSecretStoreKey for the key of the secret
	// store, which has no ID.
	KeyID string

	// NeededFor is what can't be read without the key.
	NeededFor string
}

// SnapshotHeader is the first entry of a snapshot of the Raft state: where and when the
// state was taken. A backup is compared with it before it is restored.
type SnapshotHeader struct {
	Region       string
	NorcaVersion string

	// CreateTime is a Unix time in nanoseconds.
	CreateTime int64
}

// BackupDestinationStatus is the state of a backup on one destination.
type BackupDestinationStatus struct {
	// Name of the destination in the server configuration.
	Name string

	// Status is "verified" or "failed".
	Status string
	Error  string

	// Location is the URL of the backup folder, for example
	// s3://bucket/nomad/eu/2026/10/24/20261024T140000Z-1834567/.
	Location string

	// EncryptionMode and RecipientsFingerprint describe the client-side
	// encryption of the objects on this destination.
	EncryptionMode        string
	RecipientsFingerprint string

	// Objects are the uploaded objects by name ("state", "keyring").
	Objects map[string]*BackupObject

	Duration time.Duration
}

// BackupObject is an encrypted object of a backup.
type BackupObject struct {
	// Key is the object key relative to the backup folder.
	Key string

	// Size and SHA256 are those of the stored (encrypted) object.
	Size   int64
	SHA256 string
}

// Usable reports whether the backup can be browsed and restored.
func (b *BackupRecord) Usable() bool {
	return b != nil && (b.Status == BackupStatusComplete || b.Status == BackupStatusPartial)
}

// Whole reports whether the backup can be restored with all that is in it: it is usable and
// lacks no key.
func (b *BackupRecord) Whole() bool {
	return b.Usable() && len(b.MissingKeys) == 0
}

// Destination returns the status of the named destination, or nil.
func (b *BackupRecord) Destination(name string) *BackupDestinationStatus {
	for _, d := range b.Destinations {
		if d.Name == name {
			return d
		}
	}
	return nil
}

// VerifiedDestinations returns the names of the destinations the backup was
// verified on.
func (b *BackupRecord) VerifiedDestinations() []string {
	var out []string
	for _, d := range b.Destinations {
		if d.Status == BackupDestinationStatusVerified {
			out = append(out, d.Name)
		}
	}
	return out
}

// Copy returns a deep copy of the record.
func (b *BackupRecord) Copy() *BackupRecord {
	if b == nil {
		return nil
	}
	nb := *b
	nb.Destinations = make([]*BackupDestinationStatus, 0, len(b.Destinations))
	for _, d := range b.Destinations {
		nd := *d
		if d.Objects != nil {
			nd.Objects = make(map[string]*BackupObject, len(d.Objects))
			for k, o := range d.Objects {
				no := *o
				nd.Objects[k] = &no
			}
		}
		nb.Destinations = append(nb.Destinations, &nd)
	}
	nb.KeyIDs = slices.Clone(b.KeyIDs)
	nb.MissingKeys = nil
	for _, k := range b.MissingKeys {
		nk := *k
		nb.MissingKeys = append(nb.MissingKeys, &nk)
	}
	nb.Seals = copySealInfos(b.Seals)
	if b.Summary != nil {
		nb.Summary = make(map[string]int, len(b.Summary))
		for k, v := range b.Summary {
			nb.Summary[k] = v
		}
	}
	if b.Labels != nil {
		nb.Labels = make(map[string]string, len(b.Labels))
		for k, v := range b.Labels {
			nb.Labels[k] = v
		}
	}
	return &nb
}

// GetID implements the IDGetter interface required for pagination.
func (b *BackupRecord) GetID() string {
	return b.ID
}

const (
	maxBackupLabels           = 32
	maxBackupLabelKeyLength   = 128
	maxBackupLabelValueLength = 1024
)

// ValidateBackupLabels checks the labels of a backup.
func ValidateBackupLabels(labels map[string]string) error {
	if len(labels) > maxBackupLabels {
		return fmt.Errorf("at most %d labels are allowed", maxBackupLabels)
	}
	for k, v := range labels {
		if k == "" || len(k) > maxBackupLabelKeyLength {
			return fmt.Errorf("label key %q must be 1 to %d characters", k, maxBackupLabelKeyLength)
		}
		if len(v) > maxBackupLabelValueLength {
			return fmt.Errorf("label %q is longer than %d characters", k, maxBackupLabelValueLength)
		}
	}
	return nil
}

// BackupScheduleStatus is the state of the backup schedule of a region.
type BackupScheduleStatus struct {
	// Enabled reports whether scheduled backups are enabled.
	Enabled bool

	// Interval or Schedule (cron) of the scheduled backups.
	Interval time.Duration
	Schedule string

	// Destinations are the names of the configured destinations.
	Destinations []string

	LastSuccess   time.Time
	LastSuccessID string
	LastAttempt   time.Time
	LastError     string
	NextDue       time.Time

	// Overdue is set when the last successful backup is older than two
	// intervals.
	Overdue bool

	// DatedAheadID is the newest scheduled backup whose time is still to come, as the
	// clock of the server that took it was ahead. It does not count for the schedule.
	DatedAheadID string

	// SigningKeyMissing is set when this server has no key to sign backups, but others were
	// signed lately, LastSignedID the last.
	SigningKeyMissing bool
	LastSignedID      string

	// MissingKeys are the keys that the last backup lacks.
	MissingKeys []*BackupMissingKey
}

// BackupUpsertRequest is the Raft request of creating or updating backup
// records.
type BackupUpsertRequest struct {
	Backups []*BackupRecord
	WriteRequest
}

// BackupDeleteRequest deletes backups: over RPC the backup objects and the
// record, in Raft the records only.
type BackupDeleteRequest struct {
	IDs []string
	WriteRequest
}

// BackupListRequest lists the backups of a region.
type BackupListRequest struct {
	QueryOptions
}

// BackupListResponse is the list of backups, newest first, with the state of
// the schedule.
type BackupListResponse struct {
	Backups  []*BackupRecord
	Schedule *BackupScheduleStatus
	QueryMeta
}

// BackupSpecificRequest addresses a single backup.
type BackupSpecificRequest struct {
	ID string
	QueryOptions
}

// SingleBackupResponse returns a single backup.
type SingleBackupResponse struct {
	Backup *BackupRecord
	QueryMeta
}

// BackupSaveRequest starts a manual backup.
type BackupSaveRequest struct {
	Labels map[string]string
	Pin    bool

	// Detach returns as soon as the snapshot is taken, with the ID of the
	// backup, instead of waiting for the upload.
	Detach bool
	WriteRequest
}

// BackupSaveResponse is the result of a manual backup.
type BackupSaveResponse struct {
	ID string

	// Backup is the finished backup; nil for a detached request.
	Backup *BackupRecord
	WriteMeta
}

// BackupUpdateRequest pins, unpins or labels a backup.
type BackupUpdateRequest struct {
	ID     string
	Pinned *bool

	// Labels replace the labels of the backup when not nil. Use
	// RemoveLabels to remove single labels.
	Labels       map[string]string
	RemoveLabels []string
	WriteRequest
}

// BackupUpdateResponse returns the updated backup.
type BackupUpdateResponse struct {
	Backup *BackupRecord
	WriteMeta
}

// BackupContentsRequest browses the content of a backup. The backup is
// decrypted with AgeIdentity, which is never stored or logged.
type BackupContentsRequest struct {
	ID string

	// Type is one of BackupContentTypes.
	Type string

	// Destination selects the store to read from; empty picks the first
	// verified one.
	Destination string

	// JobID filters job versions, deployments and allocations of a job.
	JobID string

	// PathPrefix filters Variables by path, and other objects by ID.
	PathPrefix string

	// AgeIdentity is the age private key (identity file content).
	AgeIdentity string

	QueryOptions
}

// BackupContentsResponse returns the content of a backup.
type BackupContentsResponse struct {
	Contents *BackupContents
	QueryMeta
}

// BackupContents is the content of a backup of a single type. Variables
// values are never returned.
type BackupContents struct {
	BackupID  string
	RaftIndex uint64
	Type      string

	Namespaces  []*Namespace
	Jobs        []*BackupJobStub
	JobVersions []*Job
	Variables   []*BackupVariableStub
	Secrets     []*SecretStub
	ACLPolicies []*ACLPolicyListStub
	ACLRoles    []*ACLRoleListStub
	Deployments []*Deployment
	Allocations []*AllocListStub
	ConsulKV    []*BackupConsulKVStub

	// Objects are the objects of the types without a list of their own.
	Objects []*BackupObjectStub
}

// BackupObjectStub is an object of a backup: its identity and a description,
// never a token, a credential or a specification.
type BackupObjectStub struct {
	// Namespace is empty for the objects of the region.
	Namespace string

	// ID is the name of the object; the accessor ID of an ACL token,
	// "<group>/<kind>/<name>" of a custom object, "<source namespace>/<source> ->
	// <destination>" of a service intention.
	ID string

	// Detail is a short description of the object.
	Detail      string
	ModifyIndex uint64
}

// BackupConsulKVStub is a key of the Consul KV in a backup (Norca).
type BackupConsulKVStub struct {
	// Namespace and Path are the namespace and the Variables path the key
	// is kept under (the kv block of the clients).
	Namespace string
	Path      string
	Key       string
	Size      int
	Revision  uint64
	Created   time.Time

	// SHA256 is the hash of the value; the value itself is not returned.
	SHA256 string
}

// BackupJobStub summarizes a job and its versions in a backup.
type BackupJobStub struct {
	ID             string
	Namespace      string
	Name           string
	Type           string
	Status         string
	Stop           bool
	Version        uint64
	Versions       []uint64
	SubmitTime     int64
	JobModifyIndex uint64
	ModifyIndex    uint64
}

// BackupVariableStub is a Variables entry of a backup: its path and the
// names of its keys (when the keyring of the backup could be read).
type BackupVariableStub struct {
	Namespace   string
	Path        string
	Keys        []string
	CreateTime  int64
	ModifyTime  int64
	ModifyIndex uint64
}

// BackupDiffRequest compares a backup with the current state or another
// backup.
type BackupDiffRequest struct {
	ID string

	// Against is "current" (the default) or the ID of another backup.
	Against string

	// Type restricts the comparison to one of BackupContentTypes.
	Type string

	// JobID restricts the comparison to a job; the response then contains
	// the job diff between the two sides.
	JobID string

	Destination string
	AgeIdentity string
	QueryOptions
}

// BackupDiffResponse returns the comparison.
type BackupDiffResponse struct {
	Diff *BackupDiff
	QueryMeta
}

// BackupDiff lists the objects that differ between From (a backup) and To
// (the current state or a newer backup): "added" exists only in To,
// "deleted" only in From.
type BackupDiff struct {
	From      string
	To        string
	FromIndex uint64
	ToIndex   uint64
	Objects   []*BackupObjectDiff

	// JobDiff is the diff of the job from From to To, when the request
	// named a job that exists on both sides.
	JobDiff *JobDiff
}

const (
	BackupDiffAdded    = "added"
	BackupDiffDeleted  = "deleted"
	BackupDiffModified = "modified"
)

// BackupObjectDiff is an object that differs between the two sides.
type BackupObjectDiff struct {
	// Type is the content type (jobs, variables, ...).
	Type      string
	Change    string
	Namespace string
	ID        string

	FromVersion     *uint64
	ToVersion       *uint64
	FromModifyIndex uint64
	ToModifyIndex   uint64
	FromStatus      string
	ToStatus        string
}

// BackupRestoreItem selects an object to restore from a backup.
type BackupRestoreItem struct {
	// Type is one of the BackupRestoreItem constants.
	Type string

	// Namespace of a job or a Variables entry.
	Namespace string

	// ID is the job ID, Variables path, namespace name, ACL policy name or
	// ACL role name.
	ID string

	// Version of the job or the secret in the backup; nil restores the
	// version that was current at the time of the backup.
	Version *uint64

	// CheckIndex is the check-and-set index of a Variables entry: 0 (the
	// default) restores the entry only if it does not exist, otherwise it
	// must be the current modify index of the entry. For a secret it is an
	// optional guard: nil writes the restored value as a new version in any
	// case, 0 only if the secret does not exist, otherwise it must be the
	// current modify index of the secret.
	CheckIndex *uint64

	// WithMetadata restores the metadata of a secret (labels, owner,
	// description, expiry, rotation and max versions) from the backup too;
	// by default only the value is restored and the current metadata is
	// kept. A secret that does not exist gets the backup's metadata either
	// way.
	WithMetadata bool
}

func (i *BackupRestoreItem) String() string {
	switch i.Type {
	case BackupRestoreItemJob:
		if i.Version != nil {
			return fmt.Sprintf("job %s/%s@%d", i.Namespace, i.ID, *i.Version)
		}
		return fmt.Sprintf("job %s/%s", i.Namespace, i.ID)
	case BackupRestoreItemVariable:
		return fmt.Sprintf("variable %s/%s", i.Namespace, i.ID)
	case BackupRestoreItemSecret:
		if i.Version != nil {
			return fmt.Sprintf("secret %s/%s version %d", i.Namespace, i.ID, *i.Version)
		}
		return fmt.Sprintf("secret %s/%s", i.Namespace, i.ID)
	default:
		return fmt.Sprintf("%s %s", i.Type, i.ID)
	}
}

// BackupRestoreRequest restores from a backup. The selective mode restores
// Items; the full mode requests a full region restore that a second
// administrator must approve. Confirm must be the name of the region for a
// full restore.
type BackupRestoreRequest struct {
	ID          string
	Mode        string
	Items       []*BackupRestoreItem
	DryRun      bool
	Confirm     string
	Destination string
	AgeIdentity string
	WriteRequest
}

// BackupRestoreResponse is the result (or the preview) of a restore.
type BackupRestoreResponse struct {
	// Restore is the restore record; nil for a dry run.
	Restore *BackupRestore
	Results []*BackupRestoreItemResult

	// Preview is the effect of a full restore on the current state.
	Preview *BackupRestorePreview

	// Warnings of a selective restore; those of a full one are in the preview.
	Warnings []string
	WriteMeta
}

// BackupRestorePreview summarizes what a full restore would change, from
// the comparison of the backup with the current state. The cluster is not
// touched to compute it.
type BackupRestorePreview struct {
	BackupID     string
	Region       string
	BackupIndex  uint64
	CurrentIndex uint64

	// Counts are the number of changed objects by "<type>/<change>", where
	// the type is a backup content type and the change is "removed" (the
	// object exists only now), "restored" (only in the backup) or
	// "reverted" (it differs).
	Counts map[string]int

	// AllocationsStopped is the number of running allocations that are not
	// in the backup; their clients stop them after the restore.
	AllocationsStopped int

	// ACLTokensRemoved is the number of ACL tokens created after the backup.
	ACLTokensRemoved int

	// SecretLeasesLost is the number of live leases of dynamic secrets
	// issued after the backup. Their records are lost, so their credentials
	// can't be revoked and stay valid until they expire.
	SecretLeasesLost int

	// KeysAdded are the IDs of the root keys of the backup that are missing
	// from the current keyring.
	KeysAdded []string

	// Warnings explain risky effects, for example the deletion of the ACL
	// tokens created after the backup.
	Warnings []string

	// Objects are the changed objects, From being the backup and To the
	// current state; truncated to the first entries when Truncated is set.
	Objects   []*BackupObjectDiff
	Truncated bool
}

// BackupRestoreApproveRequest approves a pending full restore and runs it.
// The approver supplies the age identity: it is not kept between the
// request and the approval.
type BackupRestoreApproveRequest struct {
	RestoreID   string
	AgeIdentity string
	WriteRequest
}

// BackupRestoreRejectRequest rejects (or withdraws) a pending full restore.
type BackupRestoreRejectRequest struct {
	RestoreID string
	Reason    string
	WriteRequest
}

// BackupRestoreSpecificRequest addresses a restore record.
type BackupRestoreSpecificRequest struct {
	RestoreID string
	QueryOptions
}

// SingleBackupRestoreResponse returns a restore record.
type SingleBackupRestoreResponse struct {
	Restore *BackupRestore
	QueryMeta
}

// BackupRestoreListRequest lists the restore records of the region.
type BackupRestoreListRequest struct {
	QueryOptions
}

// BackupRestoreListResponse returns the restore records, newest first.
type BackupRestoreListResponse struct {
	Restores []*BackupRestore
	QueryMeta
}

// KeyringRestoreRequest adds root keys of a backup to the keystore of the
// servers of the region, alongside the existing keys. LocalOnly is set by
// the server that fans the request out to the other servers.
type KeyringRestoreRequest struct {
	Keys      []*RootKey
	LocalOnly bool

	// WrappedKeys (Norca) replace Keys in the fan-out of a region with a
	// seal other than aead: the keys wrapped by those seals, which every
	// server unwraps with its own unsealed seal.
	WrappedKeys []*KeyEncryptionKeyWrapper
	WriteRequest
}

// KeyringRestoreResponse lists the keys added to each server's keystore.
type KeyringRestoreResponse struct {
	// Added are the IDs of the keys this server did not have.
	Added []string

	// Servers are the names of the servers that hold the keys now, and
	// Errors the servers that failed, by name.
	Servers []string
	Errors  map[string]string
	WriteMeta
}

// BackupRestoreItemResult is the outcome of restoring a single item.
type BackupRestoreItemResult struct {
	Item *BackupRestoreItem

	// Action is "create", "update" or "none".
	Action string

	// Description is a human readable description of the change.
	Description string

	// CurrentIndex is the modify index of the current object, if any; it is
	// the check index to use when restoring a Variables entry over an
	// existing one.
	CurrentIndex uint64

	// Index is the Raft index of the write; 0 for a dry run or an error.
	Index uint64
	Error string

	// BackupVersion is the version of a secret in the backup whose value
	// was restored, and NewVersion the version the restore wrote (for a
	// dry run, the version it would write).
	BackupVersion uint64
	NewVersion    uint64
}

// BackupRestore is the record of a restore, and the audit trail of who
// requested, approved or rejected it. A full restore waits in the pending
// status for the approval of a second administrator until ExpiresAt.
type BackupRestore struct {
	ID       string
	BackupID string
	Mode     string
	Items    []*BackupRestoreItem
	Status   string

	StatusDescription string
	Results           []*BackupRestoreItemResult

	// RequestedBy is the accessor ID (or the identity) of the requester,
	// RequestedByName the name of the token.
	RequestedBy     string
	RequestedByName string

	// Approvals are the identities of the approvers (full restore), as
	// RequestedBy.
	Approvals  []string
	ApprovedAt time.Time

	// RejectedBy is the identity that rejected a pending full restore.
	RejectedBy string

	// Destination the backup of a full restore is read from.
	Destination string

	// ManifestChecksum is the SHA-256 of the manifest that a full restore was requested
	// for, without the labels and the pin. Another manifest is not approved.
	ManifestChecksum string

	// ExpiresAt is the end of the approval period of a full restore.
	ExpiresAt time.Time

	// PreRestoreBackupID is the automatic backup taken before a full
	// restore, to undo it.
	PreRestoreBackupID string

	// Preview is the effect of a full restore computed at request time.
	Preview *BackupRestorePreview

	CreateTime  time.Time
	ModifyTime  time.Time
	CreateIndex uint64
	ModifyIndex uint64
}

// Expired reports whether a pending restore is past its approval period.
func (r *BackupRestore) Expired(now time.Time) bool {
	return r.Status == BackupRestoreStatusPending && !r.ExpiresAt.IsZero() && now.After(r.ExpiresAt)
}

// Copy returns a copy of the restore record; items, results and the preview
// are shared.
func (r *BackupRestore) Copy() *BackupRestore {
	if r == nil {
		return nil
	}
	nr := *r
	nr.Items = slices.Clone(r.Items)
	nr.Results = slices.Clone(r.Results)
	nr.Approvals = slices.Clone(r.Approvals)
	return &nr
}

// BackupRestoreUpsertRequest is the Raft request of creating or updating
// restore records.
type BackupRestoreUpsertRequest struct {
	Restores []*BackupRestore
	WriteRequest
}

// BackupDownloadURLRequest asks for a short-lived pre-signed URL of a backup
// object.
type BackupDownloadURLRequest struct {
	ID          string
	Destination string

	// Object is "state", "keyring" or "manifest".
	Object string
	QueryOptions
}

// BackupDownloadURLResponse returns the pre-signed URL.
type BackupDownloadURLResponse struct {
	URL       string
	ExpiresAt time.Time
	QueryMeta
}

// BackupEvent is the payload of a Backup topic event about a backup.
type BackupEvent struct {
	Backup *BackupRecord
}

// BackupRestoreEvent is the payload of a Backup topic event about a
// restore.
type BackupRestoreEvent struct {
	Restore *BackupRestore
}

// BackupTakeForLeaderRequest asks an observer server to take a backup for
// the leader (backup prefer_observer, Norca). It is sent by the leader only.
type BackupTakeForLeaderRequest struct {
	// LeaderID is the Raft ID of the leader that asks; the observer takes
	// the backup only for the current leader.
	LeaderID string

	// ID is the ID the leader gave the backup.
	ID      string
	Trigger string
	Labels  map[string]string
	Pin     bool

	// Fingerprint is the fingerprint of the leader's backup configuration.
	Fingerprint string

	WriteRequest
}

// BackupTakeForLeaderResponse is the record of the backup the observer took,
// not written to Raft yet, or why it refused to take one.
type BackupTakeForLeaderResponse struct {
	Backup *BackupRecord

	// Refused says why the observer started nothing.
	Refused string

	WriteMeta
}

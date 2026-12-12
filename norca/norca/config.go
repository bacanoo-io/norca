// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"io"
	"net"
	"os"
	"runtime"
	"time"

	log "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"golang.org/x/exp/slices"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/raftbadger"
	"github.com/bacanoo-io/norca/norca/helper/telemetry"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/deploymentwatcher"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/secretstore"
	"github.com/bacanoo-io/norca/norca/version"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/hashicorp/memberlist"
	"github.com/hashicorp/raft"
	autopilot "github.com/hashicorp/raft-autopilot"
	"github.com/hashicorp/serf/serf"
)

const (
	DefaultRegion   = "global"
	DefaultDC       = "dc1"
	DefaultSerfPort = 4648
)

func DefaultRPCAddr() *net.TCPAddr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 4647}
}

// Config is used to parameterize the server
type Config struct {
	// BootstrapExpect mode is used to automatically bring up a
	// collection of Nomad servers. This can be used to automatically
	// bring up a collection of nodes.
	//
	// The BootstrapExpect can be of any of the following values:
	//  1: Server will form a single node cluster and become a leader immediately
	//  N, larger than 1: Server will wait until it's connected to N servers
	//      before attempting leadership and forming the cluster.  No Raft Log operation
	//      will succeed until then.
	//  0: Server will wait to get a Raft configuration from another node and may not
	//      attempt to form a cluster or establish leadership on its own.
	BootstrapExpect int

	// DataDir is the directory to store our state in
	DataDir string

	// DevMode is used for development purposes only and limits the
	// use of persistence or state.
	DevMode bool

	// EnableDebug is used to enable debugging RPC endpoints
	// in the absence of ACLs
	EnableDebug bool

	// EnableEventBroker is used to enable or disable state store
	// event publishing
	EnableEventBroker bool

	// EventBufferSize is the amount of events to hold in memory.
	EventBufferSize int64

	// JobMaxSourceSize limits the maximum size of a jobs source hcl/json
	// before being discarded automatically. A value of zero indicates no job
	// sources will be stored.
	JobMaxSourceSize int

	// LogOutput is the location to write logs to. If this is not set,
	// logs will go to stderr.
	LogOutput io.Writer

	// Logger is the logger used by the server.
	Logger log.InterceptLogger

	// RPCAddr is the RPC address used by Nomad. This should be reachable
	// by the other servers and clients
	RPCAddr *net.TCPAddr

	// ClientRPCAdvertise is the address that is advertised to client nodes for
	// the RPC endpoint. This can differ from the RPC address, if for example
	// the RPCAddr is unspecified "0.0.0.0:4646", but this address must be
	// reachable
	ClientRPCAdvertise *net.TCPAddr

	// ServerRPCAdvertise is the address that is advertised to other servers for
	// the RPC endpoint. This can differ from the RPC address, if for example
	// the RPCAddr is unspecified "0.0.0.0:4646", but this address must be
	// reachable
	ServerRPCAdvertise *net.TCPAddr

	// RaftConfig is the configuration used for Raft in the local DC
	RaftConfig *raft.Config

	// RaftTimeout is applied to any network traffic for raft. Defaults to 10s.
	RaftTimeout time.Duration

	// Role is the role of this server in the Raft cluster of its region:
	// voter (default), standby or observer (see ServerRole). Standbys and
	// observers are never promoted to voters by autopilot.
	Role ServerRole

	// (Enterprise-only) RedundancyZone is the redundancy zone to use for this server.
	RedundancyZone string

	// (Enterprise-only) UpgradeVersion is the custom upgrade version to use when
	// performing upgrade migrations.
	UpgradeVersion string

	// SerfConfig is the configuration for the serf cluster
	SerfConfig *serf.Config

	// Node name is the name we use to advertise. Defaults to hostname.
	NodeName string

	// NodeID is the uuid of this server.
	NodeID string

	// Region is the region this Nomad server belongs to.
	Region string

	// AuthoritativeRegion is the region which is treated as the authoritative source
	// for ACLs and Policies. This provides a single source of truth to resolve conflicts.
	AuthoritativeRegion string

	// Datacenter is the datacenter this Nomad server belongs to.
	Datacenter string

	// Build is a string that is gossiped around, and can be used to help
	// operators track which versions are actively deployed
	Build string

	// NorcaBuild is the Norca product version gossiped by servers. Norca
	// features gate on it rather than on Build.
	NorcaBuild string

	// ReleaseFromRendered converts a release request rendered from a pack
	// of a cluster registry (api types) into a release request. The agent
	// sets it: the job conversion lives in command/agent.
	ReleaseFromRendered func(name string, rendered *api.ReleaseApplyRequest, namespace string) (*structs.ReleaseApplyRequest, error)

	// Revision is a string that carries the version.GitCommit of Nomad that
	// was compiled.
	Revision string

	// NumSchedulers is the number of scheduler thread that are run.
	// This can be as many as one per core, or zero to disable this server
	// from doing any scheduling work.
	NumSchedulers int

	// EnabledSchedulers controls the set of sub-schedulers that are
	// enabled for this server to handle. This will restrict the evaluations
	// that the workers dequeue for processing.
	EnabledSchedulers []string

	// ReconcileInterval controls how often we reconcile the strongly
	// consistent store with the Serf info. This is used to handle nodes
	// that are force removed, as well as intermittent unavailability during
	// leader election.
	ReconcileInterval time.Duration

	// EvalGCInterval is how often we dispatch a job to GC evaluations
	EvalGCInterval time.Duration

	// EvalGCThreshold is how "old" an evaluation must be to be eligible
	// for GC. This gives users some time to debug a failed evaluation.
	//
	// Please note that the rules for GC of evaluations which belong to a batch
	// job are separate and controlled by `BatchEvalGCThreshold`
	EvalGCThreshold time.Duration

	// BatchEvalGCThreshold is how "old" an evaluation must be to be eligible
	// for GC if the eval belongs to a batch job.
	BatchEvalGCThreshold time.Duration

	// JobGCInterval is how often we dispatch a job to GC jobs that are
	// available for garbage collection.
	JobGCInterval time.Duration

	// JobGCThreshold is how old a job must be before it eligible for GC. This gives
	// the user time to inspect the job.
	JobGCThreshold time.Duration

	// NodeGCInterval is how often we dispatch a job to GC failed nodes.
	NodeGCInterval time.Duration

	// NodeGCThreshold is how "old" a node must be to be eligible
	// for GC. This gives users some time to view and debug a failed nodes.
	NodeGCThreshold time.Duration

	// DeploymentGCInterval is how often we dispatch a job to GC terminal
	// deployments.
	DeploymentGCInterval time.Duration

	// DeploymentGCThreshold is how "old" a deployment must be to be eligible
	// for GC. This gives users some time to view terminal deployments.
	DeploymentGCThreshold time.Duration

	// CSIPluginGCInterval is how often we dispatch a job to GC unused plugins.
	CSIPluginGCInterval time.Duration

	// CSIPluginGCThreshold is how "old" a plugin must be to be eligible
	// for GC. This gives users some time to debug plugins.
	CSIPluginGCThreshold time.Duration

	// CSIVolumeClaimGCInterval is how often we dispatch a job to GC
	// volume claims.
	CSIVolumeClaimGCInterval time.Duration

	// CSIVolumeClaimGCThreshold is how "old" a volume must be to be
	// eligible for GC. This gives users some time to debug volumes.
	CSIVolumeClaimGCThreshold time.Duration

	// OneTimeTokenGCInterval is how often we dispatch a job to GC
	// one-time tokens.
	OneTimeTokenGCInterval time.Duration

	// ACLTokenExpirationGCInterval is how often we dispatch a job to GC
	// expired ACL tokens.
	ACLTokenExpirationGCInterval time.Duration

	// ACLTokenExpirationGCThreshold controls how "old" an expired ACL token
	// must be to be collected by GC.
	ACLTokenExpirationGCThreshold time.Duration

	// RootKeyGCInterval is how often we dispatch a job to GC
	// encryption key metadata
	RootKeyGCInterval time.Duration

	// RootKeyGCThreshold is how "old" encryption key metadata must be
	// to be eligible for GC.
	RootKeyGCThreshold time.Duration

	// ObjectTombstoneGCThreshold is how "old" the tombstone of a deleted
	// custom object must be to be collected. The event log of the deleted
	// object is kept as long as its tombstone.
	ObjectTombstoneGCThreshold time.Duration

	// RootKeyRotationThreshold is how "old" an active key can be
	// before it's rotated
	RootKeyRotationThreshold time.Duration

	// VariablesRekeyInterval is how often we dispatch a job to
	// rekey any variables associated with a key in the Rekeying state
	VariablesRekeyInterval time.Duration

	// EvalNackTimeout controls how long we allow a sub-scheduler to
	// work on an evaluation before we consider it failed and Nack it.
	// This allows that evaluation to be handed to another sub-scheduler
	// to work on. Defaults to 60 seconds. This should be long enough that
	// no evaluation hits it unless the sub-scheduler has failed.
	EvalNackTimeout time.Duration

	// EvalDeliveryLimit is the limit of attempts we make to deliver and
	// process an evaluation. This is used so that an eval that will never
	// complete eventually fails out of the system.
	EvalDeliveryLimit int

	// EvalNackInitialReenqueueDelay is the delay applied before reenqueuing a
	// Nacked evaluation for the first time. This value should be small as the
	// initial Nack can be due to a down machine and the eval should be retried
	// quickly for liveliness.
	EvalNackInitialReenqueueDelay time.Duration

	// EvalNackSubsequentReenqueueDelay is the delay applied before reenqueuing
	// an evaluation that has been Nacked more than once. This delay is
	// compounding after the first Nack. This value should be significantly
	// longer than the initial delay as the purpose it severs is to apply
	// back-pressure as evaluations are being Nacked either due to scheduler
	// failures or because they are hitting their Nack timeout, both of which
	// are signs of high server resource usage.
	EvalNackSubsequentReenqueueDelay time.Duration

	// EvalFailedFollowupBaselineDelay is the minimum time waited before
	// retrying a failed evaluation.
	EvalFailedFollowupBaselineDelay time.Duration

	// EvalReapCancelableInterval is the interval for the periodic reaping of
	// cancelable evaluations. Cancelable evaluations are canceled whenever any
	// eval is ack'd but this sweeps up on quiescent clusters. This config value
	// exists only for testing.
	EvalReapCancelableInterval time.Duration

	// EvalFailedFollowupDelayRange defines the range of additional time from
	// the baseline in which to wait before retrying a failed evaluation. The
	// additional delay is selected from this range randomly.
	EvalFailedFollowupDelayRange time.Duration

	// NodePlanRejectionEnabled controls if node rejection tracker is enabled.
	NodePlanRejectionEnabled bool

	// NodePlanRejectionThreshold is the number of times a node must have a
	// plan rejection before it is set as ineligible.
	NodePlanRejectionThreshold int

	// NodePlanRejectionWindow is the time window used to track plan
	// rejections for nodes.
	NodePlanRejectionWindow time.Duration

	// MinHeartbeatTTL is the minimum time between heartbeats.
	// This is used as a floor to prevent excessive updates.
	MinHeartbeatTTL time.Duration

	// MaxHeartbeatsPerSecond is the maximum target rate of heartbeats
	// being processed per second. This allows the TTL to be increased
	// to meet the target rate.
	MaxHeartbeatsPerSecond float64

	// HeartbeatGrace is the additional time given as a grace period
	// beyond the TTL to account for network and processing delays
	// as well as clock skew.
	HeartbeatGrace time.Duration

	// FailoverHeartbeatTTL is the TTL applied to heartbeats after
	// a new leader is elected, since we no longer know the status
	// of all the heartbeats.
	FailoverHeartbeatTTL time.Duration

	// ConsulConfig is this Agent's Consul configuration
	ConsulConfig *config.ConsulConfig

	// VaultConfig is this Agent's Vault configuration
	VaultConfig *config.VaultConfig

	// RPCHoldTimeout is how long an RPC can be "held" before it is errored.
	// This is used to paper over a loss of leadership by instead holding RPCs,
	// so that the caller experiences a slow response rather than an error.
	// This period is meant to be long enough for a leader election to take
	// place, and a small jitter is applied to avoid a thundering herd.
	RPCHoldTimeout time.Duration

	// TLSConfig holds various TLS related configurations. It is the initial
	// configuration only: the server swaps in reloaded TLS configurations
	// separately, so server code must read it through Server.getTLSConfig.
	TLSConfig *config.TLSConfig

	// ACLEnabled controls if ACL enforcement and management is enabled.
	ACLEnabled bool

	// ReplicationBackoff is how much we backoff when replication errors.
	// This is a tunable knob for testing primarily.
	ReplicationBackoff time.Duration

	// AutoRevertAnyStable lets the automatic revert of a deployment go to the
	// latest stable version of a job with bound ACL policies even when that
	// version was registered before the policies last changed (Norca, the
	// server option auto_revert_bound_policies, "any_stable" by default).
	// Off ("strict"), such a deployment fails without a revert.
	AutoRevertAnyStable bool

	// ReplicationToken is the ACL Token Secret ID used to fetch from
	// the Authoritative Region.
	ReplicationToken string

	// TokenMinExpirationTTL is used to enforce the lowest acceptable value for
	// ACL token expiration.
	ACLTokenMinExpirationTTL time.Duration

	// TokenMaxExpirationTTL is used to enforce the highest acceptable value
	// for ACL token expiration.
	ACLTokenMaxExpirationTTL time.Duration

	// StatsCollectionInterval is the interval at which the Nomad server
	// publishes metrics which are periodic in nature like updating gauges
	StatsCollectionInterval time.Duration

	// DisableDispatchedJobSummaryMetrics allows for ignore dispatched jobs when
	// publishing Job summary metrics
	DisableDispatchedJobSummaryMetrics bool

	// DisableRPCRateMetricsLabels drops the label for the identity of the
	// requester when publishing metrics on RPC rate on the server. This may be
	// useful to control metrics collection costs in environments where request
	// rate is well-controlled but cardinality of requesters is high.
	DisableRPCRateMetricsLabels bool

	// AutopilotConfig is used to apply the initial autopilot config when
	// bootstrapping.
	AutopilotConfig *structs.AutopilotConfig

	// ServerHealthInterval is the frequency with which the health of the
	// servers in the cluster will be updated.
	ServerHealthInterval time.Duration

	// AutopilotInterval is the frequency with which the leader will perform
	// autopilot tasks, such as promoting eligible non-voters and removing
	// dead servers.
	AutopilotInterval time.Duration

	// autopilotRaft, when set, wraps the Raft that autopilot changes the
	// configuration through. For tests: a Raft that does not apply a
	// promotion autopilot asked for.
	autopilotRaft func(autopilot.Raft) autopilot.Raft

	// mtlsCAInterval, when set, is the interval of the CA loop of the
	// native mTLS instead of mtlsCAInterval of the package. For tests: a
	// long interval shows that a root key rotation wakes the loop.
	mtlsCAInterval time.Duration

	// snapshotCSI, when set, is how the operator of snapshot schedules
	// reaches the CSI controller plugins. For tests: a fake plugin.
	snapshotCSI snapshotCSI

	// volumeCSI, when set, is how the operator of volume requests reaches
	// the CSI controller plugins. For tests: a fake plugin.
	volumeCSI volumeCSI

	// volumeRequestRetryBase, when set, is the first wait of the operator of
	// volume requests after a failed attempt, instead of
	// volumeRequestRetryBase of the package. For tests.
	volumeRequestRetryBase time.Duration

	// volumeRequestBeforeRegister, when set, runs right before the operator
	// of volume requests sends the register of a volume it has read. For
	// tests: what is committed between the read and the register.
	volumeRequestBeforeRegister func(vol *structs.CSIVolume)

	// tenantBeforeWrite, when set, runs right before the tenant operator
	// writes a namespace, quota, ACL policy, ACL role or network policy its
	// pass read. For tests: what is committed between the read and the write.
	tenantBeforeWrite func(ref tenantResourceRef)

	// tenantBeforeDelete, when set, runs right before the tenant operator
	// deletes a resource of a tenant. For tests: what happens between the
	// decision to delete and the deletion.
	tenantBeforeDelete func(ref tenantResourceRef)

	// releaseBeforeApply, when set, runs right before a release operation
	// writes a resource of its pack; release is "namespace/name". For
	// tests: what is committed while the operation runs.
	releaseBeforeApply func(release string, ref *structs.ReleaseResourceRef)

	// releaseBeforeRestore, when set, runs right before a failed atomic
	// release operation writes back or deletes a resource it read to
	// restore it. For tests: what is committed between that read and the
	// write.
	releaseBeforeRestore func(release string, ref *structs.ReleaseResourceRef)

	// releaseBeforeDelete, when set, runs right before a release operation
	// deletes a resource the release recorded (a removal or an uninstall).
	// For tests: what happens while the operation runs.
	releaseBeforeDelete func(release string, ref *structs.ReleaseResourceRef)

	// releaseBeforeRevision, when set, runs right before a release operation
	// writes a revision of its release, or with deleting deletes one. For
	// tests: what happens while the operation runs.
	releaseBeforeRevision func(release string, rev *structs.ReleaseRevision, deleting bool)

	// releaseBeforeTakeOver, when set, runs right before a release operation
	// removes the resources it took over from the release that owned them.
	// For tests: what happens while the operation runs.
	releaseBeforeTakeOver func(release, owner string)

	// DefaultSchedulerConfig configures the initial scheduler config to be persisted in Raft.
	// Once the cluster is bootstrapped, and Raft persists the config (from here or through API)
	// and this value is ignored.
	DefaultSchedulerConfig structs.SchedulerConfiguration `hcl:"default_scheduler_config"`

	// RPCHandshakeTimeout is the deadline by which RPC handshakes must
	// complete. The RPC handshake includes the first byte read as well as
	// the TLS handshake and subsequent byte read if TLS is enabled.
	//
	// The deadline is reset after the first byte is read so when TLS is
	// enabled RPC connections may take (timeout * 2) to complete.
	//
	// 0 means no timeout.
	RPCHandshakeTimeout time.Duration

	// RPCMaxConnsPerClient is the maximum number of concurrent RPC
	// connections from a single IP address. nil/0 means no limit.
	RPCMaxConnsPerClient int

	// SearchConfig provides knobs for Search API.
	SearchConfig *structs.SearchConfig

	// RaftStore is the store of the raft log: "badger" (default) or
	// "boltdb".
	RaftStore string

	// RaftBadger configures the Badger database of the raft log; the server
	// sets the path. Zero values take the server values of its profile.
	RaftBadger raftbadger.Options

	// RaftBoltNoFreelistSync configures whether freelist syncing is enabled
	// in the BoltDB raft log (RaftStore "boltdb").
	RaftBoltNoFreelistSync bool

	// AgentShutdown is used to call agent.Shutdown from the context of a Server
	// It is used primarily for licensing
	AgentShutdown func() error

	// DeploymentQueryRateLimit is in queries per second and is used by the
	// DeploymentWatcher to throttle the amount of simultaneously deployments
	DeploymentQueryRateLimit float64

	// Autoscaler configures the built-in autoscaler.
	Autoscaler *autoscaler.Config

	// Backup configures the scheduled backups to S3-compatible stores and
	// directories.
	Backup *backup.Config

	// Bus configures the system bus, the embedded NATS server. It is
	// disabled by default here; the agent enables it on servers.
	Bus *bus.Config

	// Federation is the federation block of the agent: the regions that
	// share a configuration package and the origin that publishes it. nil
	// without the block. It is validated by the agent.
	Federation *config.FederationConfig

	// FederationReconcileInterval, FederationPruneInterval and
	// FederationRemoteInterval are the periods of the federation loops
	// (streams of the leader, pruning of the package versions, leaf remote
	// of the bus). Zero means the defaults of 30 s, 1 min and 30 s. Each loop
	// reads its period once when it starts. Not part of the agent
	// configuration; tests shorten them.
	FederationReconcileInterval time.Duration
	FederationPruneInterval     time.Duration
	FederationRemoteInterval    time.Duration

	// federationLoopsOff stops federationLeader from starting any loop. Only
	// tests set it, to call the steps of the loops directly.
	federationLoopsOff bool

	// federationPromotionHook replaces the promotion hook of the server
	// (Server.federationPromotionHook) when set. Only tests set it.
	federationPromotionHook FederationPromotionHook

	// federationPublishIsLeader replaces the leadership check of a publish
	// (Server.federationPublishLeads) when set. Only tests set it.
	federationPublishIsLeader func() bool

	// federationPublishStep is called by a publish right before it checks
	// again that it leads the region and is the origin ("check"), right
	// before it writes the object ("object") and right before its last check
	// of the federation block and the pointer ("pointer"), when set. Only
	// tests set it, to act as another publisher or a reload in between.
	federationPublishStep func(step string)

	// MetricsStore configures the history of the task group usage the
	// clients publish on the bus, kept in <DataDir>/tsdb. nil (the default
	// here) disables it; the agent enables it on servers.
	MetricsStore *metricsstore.Config

	// RiggerFetchLimits bound what the fetcher of Rigger writes into the
	// cache of this server of one commit of a git repository: the bytes of
	// its tree, the bytes of one file and the number of its files. A limit
	// that is not positive takes the default of a server
	// (riggerFetchLimits). The fetcher takes them when it is made: a
	// change needs a restart.
	RiggerFetchLimits fetch.Limits

	// RiggerEvaluationSteps bounds the steps of one evaluation of a module
	// or a stack by Rigger on this server (rigger.Limits.Steps); one that
	// is not positive takes the default of the library (riggerLimits).
	RiggerEvaluationSteps int

	// RiggerProcessLimits bound the process this server evaluates the
	// modules and stacks of a Rigger operation in: its memory (Linux) and
	// the time of one evaluation. A limit that is not positive takes the
	// default (rigger_child.go).
	RiggerProcessLimits RiggerProcessLimits

	// TelemetrySink is the in-memory sink of the agent's telemetry (what
	// /v1/metrics shows). The metrics store reads the Raft commit and
	// AppendEntries times from it; nil leaves them out.
	TelemetrySink *metrics.InmemSink

	// Tracing is the trace instrumentation of the agent (telemetry.otlp);
	// nil without the otlp block, and then the server traces nothing.
	Tracing *telemetry.Tracing

	// EventExport sends the events of the event stream of the region as
	// OTLP log records (telemetry.otlp.logs.events); the leader runs it.
	// nil leaves the events unexported.
	EventExport EventExporter

	// SecretsAudit configures the append-only audit file of the built-in
	// secret store on this server; nil disables the file (the SecretAccess
	// event topic is always published).
	SecretsAudit *secretstore.AuditFileConfig

	// SecretsVaultFallback accepts jobs with vault blocks when Vault is not
	// enabled: clients without Vault serve their Vault-style lookups from
	// the built-in store (Norca). The agent enables it by default.
	SecretsVaultFallback bool

	// SecretsExpiryWarning is how long before a secret's expires_at the
	// leader announces SecretExpiring; 0 means the default of 7 days.
	SecretsExpiryWarning time.Duration

	// SecretsOperatorMaxConcurrent bounds the calls in flight to the
	// operator of a secret engine; 0 is the default of 10.
	SecretsOperatorMaxConcurrent int

	// SecretsOperatorTimeout bounds a request to the operator of a secret
	// engine, with the wait for its turn; 0 is the default of 10s.
	SecretsOperatorTimeout time.Duration

	// secretsWatcherDisabled keeps the leader from running the secrets
	// watcher; tests drive their own watcher instead.
	secretsWatcherDisabled bool

	// secretLeaseWatcherDisabled keeps the leader from running the lease
	// watcher of the dynamic secrets; tests drive their own watchers.
	secretLeaseWatcherDisabled bool

	// SecretsReplicationInterval is the longest time between two full
	// comparisons of the replicated secrets with the authoritative region
	// on the leader of another region (the blocking query on their metadata
	// returns earlier for every change); 0 means the default of 5 minutes.
	SecretsReplicationInterval time.Duration

	// secretsReplicationDisabled keeps the leader from running the
	// replication of secrets; tests drive their own rounds instead.
	secretsReplicationDisabled bool

	// JobDefaultPriority is the default Job priority if not specified.
	JobDefaultPriority int

	// JobMaxPriority is an upper bound on the Job priority.
	JobMaxPriority int

	// JobTrackedVersions is the number of historic Job versions that are kept.
	JobTrackedVersions int

	// AdmissionConfig configures the dynamic admission control webhooks.
	AdmissionConfig *config.AdmissionConfig

	// MTLSConfig configures the native mTLS certificate authority. Nil means
	// the defaults.
	MTLSConfig *config.MTLSConfig

	// KeyringConfig configures the keyring seal (Norca). Nil means the aead
	// seal.
	KeyringConfig *config.KeyringConfig

	// DiscoveryDefaultOverflowFraction is the overflow fraction filled in at
	// job registration for service discovery blocks that leave it unset
	// (Norca). It is reloadable.
	DiscoveryDefaultOverflowFraction float64
}

func (c *Config) Copy() *Config {
	if c == nil {
		return nil
	}

	nc := *c

	// Can't deep copy interfaces
	// LogOutput io.Writer
	// Logger log.InterceptLogger
	// PluginLoader loader.PluginCatalog
	// PluginSingletonLoader loader.PluginCatalog

	nc.RPCAddr = pointer.Copy(c.RPCAddr)
	nc.ClientRPCAdvertise = pointer.Copy(c.ClientRPCAdvertise)
	nc.ServerRPCAdvertise = pointer.Copy(c.ServerRPCAdvertise)
	nc.RaftConfig = pointer.Copy(c.RaftConfig)
	nc.SerfConfig = pointer.Copy(c.SerfConfig)
	nc.EnabledSchedulers = slices.Clone(c.EnabledSchedulers)
	nc.ConsulConfig = c.ConsulConfig.Copy()
	nc.VaultConfig = c.VaultConfig.Copy()
	nc.TLSConfig = c.TLSConfig.Copy()
	nc.AutopilotConfig = c.AutopilotConfig.Copy()
	nc.SearchConfig = c.SearchConfig.Copy()
	nc.AdmissionConfig = c.AdmissionConfig.Copy()
	nc.MTLSConfig = c.MTLSConfig.Copy()
	nc.KeyringConfig = c.KeyringConfig.Copy()
	nc.Federation = c.Federation.Copy()

	return &nc
}

// DefaultConfig returns the default configuration. Only used as the basis for
// merging agent or test parameters.
func DefaultConfig() *Config {
	hostname, err := os.Hostname()
	if err != nil {
		panic(err)
	}

	c := &Config{
		Region:                           DefaultRegion,
		AuthoritativeRegion:              DefaultRegion,
		Datacenter:                       DefaultDC,
		NodeName:                         hostname,
		NodeID:                           uuid.Generate(),
		NorcaBuild:                       version.NorcaVersion,
		RaftConfig:                       raft.DefaultConfig(),
		RaftTimeout:                      10 * time.Second,
		LogOutput:                        os.Stderr,
		RPCAddr:                          DefaultRPCAddr(),
		SerfConfig:                       serf.DefaultConfig(),
		NumSchedulers:                    1,
		ReconcileInterval:                60 * time.Second,
		EvalGCInterval:                   5 * time.Minute,
		EvalGCThreshold:                  1 * time.Hour,
		BatchEvalGCThreshold:             24 * time.Hour,
		JobGCInterval:                    5 * time.Minute,
		JobGCThreshold:                   4 * time.Hour,
		NodeGCInterval:                   5 * time.Minute,
		NodeGCThreshold:                  24 * time.Hour,
		DeploymentGCInterval:             5 * time.Minute,
		DeploymentGCThreshold:            1 * time.Hour,
		CSIPluginGCInterval:              5 * time.Minute,
		CSIPluginGCThreshold:             1 * time.Hour,
		CSIVolumeClaimGCInterval:         5 * time.Minute,
		CSIVolumeClaimGCThreshold:        5 * time.Minute,
		OneTimeTokenGCInterval:           10 * time.Minute,
		ACLTokenExpirationGCInterval:     5 * time.Minute,
		ACLTokenExpirationGCThreshold:    1 * time.Hour,
		RootKeyGCInterval:                10 * time.Minute,
		RootKeyGCThreshold:               1 * time.Hour,
		RootKeyRotationThreshold:         720 * time.Hour, // 30 days
		ObjectTombstoneGCThreshold:       5 * time.Minute,
		VariablesRekeyInterval:           10 * time.Minute,
		EvalNackTimeout:                  60 * time.Second,
		EvalDeliveryLimit:                3,
		EvalNackInitialReenqueueDelay:    1 * time.Second,
		EvalNackSubsequentReenqueueDelay: 20 * time.Second,
		EvalFailedFollowupBaselineDelay:  1 * time.Minute,
		EvalFailedFollowupDelayRange:     5 * time.Minute,
		EvalReapCancelableInterval:       5 * time.Second,
		MinHeartbeatTTL:                  10 * time.Second,
		MaxHeartbeatsPerSecond:           50.0,
		HeartbeatGrace:                   10 * time.Second,
		FailoverHeartbeatTTL:             300 * time.Second,
		NodePlanRejectionEnabled:         false,
		NodePlanRejectionThreshold:       15,
		NodePlanRejectionWindow:          10 * time.Minute,
		ConsulConfig:                     config.DefaultConsulConfig(),
		VaultConfig:                      config.DefaultVaultConfig(),
		RPCHoldTimeout:                   5 * time.Second,
		StatsCollectionInterval:          1 * time.Minute,
		TLSConfig:                        &config.TLSConfig{},
		ReplicationBackoff:               30 * time.Second,
		AutoRevertAnyStable:              true,
		EnableEventBroker:                true,
		EventBufferSize:                  1000,
		ACLTokenMinExpirationTTL:         1 * time.Minute,
		ACLTokenMaxExpirationTTL:         24 * time.Hour,
		AutopilotConfig: &structs.AutopilotConfig{
			CleanupDeadServers:      true,
			LastContactThreshold:    200 * time.Millisecond,
			MaxTrailingLogs:         250,
			ServerStabilizationTime: 10 * time.Second,
			StandbyFailoverAfter:    structs.DefaultStandbyFailoverAfter,
			StandbyCooldown:         structs.DefaultStandbyCooldown,
		},
		ServerHealthInterval: 2 * time.Second,
		AutopilotInterval:    10 * time.Second,
		DefaultSchedulerConfig: structs.SchedulerConfiguration{
			SchedulerAlgorithm: structs.SchedulerAlgorithmBinpack,
			PreemptionConfig: structs.PreemptionConfig{
				SystemSchedulerEnabled:   true,
				SysBatchSchedulerEnabled: false,
				BatchSchedulerEnabled:    false,
				ServiceSchedulerEnabled:  false,
			},
		},
		DeploymentQueryRateLimit: deploymentwatcher.LimitStateQueriesPerSecond,
		Autoscaler:               autoscaler.DefaultConfig(),
		Backup:                   backup.DefaultConfig(),
		Bus:                      bus.DefaultConfig(),
		JobDefaultPriority:       structs.JobDefaultPriority,
		JobMaxPriority:           structs.JobDefaultMaxPriority,
		JobTrackedVersions:       structs.JobDefaultTrackedVersions,

		DiscoveryDefaultOverflowFraction: structs.DefaultDiscoveryOverflowFraction,
	}

	// Enable all known schedulers by default
	c.EnabledSchedulers = make([]string, 0, len(scheduler.BuiltinSchedulers))
	for name := range scheduler.BuiltinSchedulers {
		c.EnabledSchedulers = append(c.EnabledSchedulers, name)
	}
	c.EnabledSchedulers = append(c.EnabledSchedulers, structs.JobTypeCore)

	// Default the number of schedulers to match the cores
	c.NumSchedulers = runtime.NumCPU()

	// Increase our reap interval to 3 days instead of 24h.
	c.SerfConfig.ReconnectTimeout = 3 * 24 * time.Hour

	// Serf should use the WAN timing, since we are using it
	// to communicate between DC's
	c.SerfConfig.MemberlistConfig = memberlist.DefaultWANConfig()
	c.SerfConfig.MemberlistConfig.BindPort = DefaultSerfPort

	// Disable shutdown on removal
	c.RaftConfig.ShutdownOnRemove = false

	// Default to Raft v3 since Nomad 1.3
	c.RaftConfig.ProtocolVersion = 3

	return c
}

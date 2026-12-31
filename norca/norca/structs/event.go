// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import "time"

// EventStreamRequest is used to stream events from a servers EventBroker
type EventStreamRequest struct {
	Topics map[Topic][]string
	Index  int

	// StartExactlyAtIndex requires the stream to contain every event from
	// Index on. If the server can no longer guarantee that, because events at
	// or after Index were dropped from its buffer or predate it, the request
	// fails with a 410 (Gone) error so the client can resynchronize.
	StartExactlyAtIndex bool

	QueryOptions
}

type EventStreamWrapper struct {
	Error *RpcError
	Event *EventJson

	// MissingIndex comes with the 410 (Gone) error of a subscription from an exact
	// index (Norca): the highest index at which its events may be missing. Zero
	// when the server does not know one.
	MissingIndex uint64
}

type Topic string

const (
	TopicDeployment     Topic = "Deployment"
	TopicEvaluation     Topic = "Evaluation"
	TopicAllocation     Topic = "Allocation"
	TopicJob            Topic = "Job"
	TopicNode           Topic = "Node"
	TopicNodePool       Topic = "NodePool"
	TopicACLPolicy      Topic = "ACLPolicy"
	TopicACLToken       Topic = "ACLToken"
	TopicACLRole        Topic = "ACLRole"
	TopicACLAuthMethod  Topic = "ACLAuthMethod"
	TopicACLBindingRule Topic = "ACLBindingRule"
	TopicService        Topic = "Service"
	TopicVariables      Topic = "Variables"
	TopicAll            Topic = "*"

	TypeNodeRegistration              = "NodeRegistration"
	TypeNodeDeregistration            = "NodeDeregistration"
	TypeNodeEligibilityUpdate         = "NodeEligibility"
	TypeNodeDrain                     = "NodeDrain"
	TypeNodeEvent                     = "NodeStreamEvent"
	TypeNodePoolUpserted              = "NodePoolUpserted"
	TypeNodePoolDeleted               = "NodePoolDeleted"
	TypeDeploymentUpdate              = "DeploymentStatusUpdate"
	TypeDeploymentPromotion           = "DeploymentPromotion"
	TypeDeploymentAllocHealth         = "DeploymentAllocHealth"
	TypeDeploymentDeleted             = "DeploymentDeleted"
	TypeAllocationCreated             = "AllocationCreated"
	TypeAllocationUpdated             = "AllocationUpdated"
	TypeAllocationUpdateDesiredStatus = "AllocationUpdateDesiredStatus"
	TypeAllocationDeleted             = "AllocationDeleted"
	TypeEvalUpdated                   = "EvaluationUpdated"
	TypeEvalDeleted                   = "EvaluationDeleted"
	TypeJobRegistered                 = "JobRegistered"
	TypeJobDeregistered               = "JobDeregistered"
	TypeJobBatchDeregistered          = "JobBatchDeregistered"
	TypePlanResult                    = "PlanResult"
	TypeACLTokenDeleted               = "ACLTokenDeleted"
	TypeACLTokenUpserted              = "ACLTokenUpserted"
	TypeACLPolicyDeleted              = "ACLPolicyDeleted"
	TypeACLPolicyUpserted             = "ACLPolicyUpserted"
	TypeACLRoleDeleted                = "ACLRoleDeleted"
	TypeACLRoleUpserted               = "ACLRoleUpserted"
	TypeACLAuthMethodUpserted         = "ACLAuthMethodUpserted"
	TypeACLAuthMethodDeleted          = "ACLAuthMethodDeleted"
	TypeACLBindingRuleUpserted        = "ACLBindingRuleUpserted"
	TypeACLBindingRuleDeleted         = "ACLBindingRuleDeleted"
	TypeServiceRegistration           = "ServiceRegistration"
	TypeServiceDeregistration         = "ServiceDeregistration"
	TypeVariableUpserted              = "VariableUpserted"
	TypeVariableDeleted               = "VariableDeleted"
)

// Event represents a change in Nomads state.
type Event struct {
	// Topic represents the primary object for the event
	Topic Topic

	// Type is a short string representing the reason for the event
	Type string

	// Key is the primary identifier of the Event, The involved objects ID
	Key string

	// Namespace is the namespace of the object, If the object is not namespace
	// aware (Node) it is left blank
	Namespace string

	// FilterKeys are a set of additional related keys that are used to include
	// events during filtering.
	FilterKeys []string

	// Index is the raft index that corresponds to the event
	Index uint64

	// Payload is the Event itself see state/events.go for a list of events
	Payload interface{}
}

// Events is a wrapper that contains a set of events for a given index.
type Events struct {
	Index  uint64
	Events []Event
}

// EventJson is a wrapper for a JSON object
type EventJson struct {
	Data []byte
}

func (j *EventJson) Copy() *EventJson {
	n := new(EventJson)
	*n = *j
	n.Data = make([]byte, len(j.Data))
	copy(n.Data, j.Data)
	return n
}

// JobEvent holds a newly updated Job.
type JobEvent struct {
	Job *Job

	// SkippedLaunch is the time of the launch that a PeriodicLaunchSkipped event is
	// about (Norca).
	SkippedLaunch *time.Time `json:",omitempty"`

	// SkipReason is why the launch was skipped, empty if an instance of the job still
	// ran (Norca).
	SkipReason string `json:",omitempty"`
}

// EvaluationEvent holds a newly updated Eval.
type EvaluationEvent struct {
	Evaluation *Evaluation
}

// AllocationEvent holds a newly updated Allocation. The
// Allocs embedded Job has been removed to reduce size.
type AllocationEvent struct {
	Allocation *Allocation
}

// EvaluationDeletedEvent holds what tells which evaluation is gone (Norca). In JSON its
// fields are those of an EvaluationEvent. It is a type of its own for its size: the garbage
// collection deletes thousands of evaluations and allocations at once.
type EvaluationDeletedEvent struct {
	Evaluation DeletedEvaluation
}

// DeletedEvaluation is the part of an evaluation in an EvaluationDeletedEvent.
type DeletedEvaluation struct {
	ID           string
	Namespace    string
	JobID        string
	DeploymentID string
	TriggeredBy  string
	Status       string
	CreateIndex  uint64
	ModifyIndex  uint64
}

// AllocationDeletedEvent holds what tells which allocation is gone (Norca), as an
// EvaluationDeletedEvent does for an evaluation.
type AllocationDeletedEvent struct {
	Allocation DeletedAllocation
}

// DeletedAllocation is the part of an allocation in an AllocationDeletedEvent.
type DeletedAllocation struct {
	ID            string
	Namespace     string
	Name          string
	JobID         string
	TaskGroup     string
	EvalID        string
	DeploymentID  string
	NodeID        string
	DesiredStatus string
	ClientStatus  string
	CreateIndex   uint64
	ModifyIndex   uint64
}

// DeploymentEvent holds a newly updated Deployment.
type DeploymentEvent struct {
	Deployment *Deployment
}

// NodeStreamEvent holds a newly updated Node
type NodeStreamEvent struct {
	Node *Node
}

// NodePoolEvent holds a newly updated NodePool.
type NodePoolEvent struct {
	NodePool *NodePool
}

type ACLTokenEvent struct {
	ACLToken *ACLToken
	secretID string
}

// ServiceRegistrationStreamEvent holds a newly updated or deleted service
// registration.
type ServiceRegistrationStreamEvent struct {
	Service *ServiceRegistration
}

// NewACLTokenEvent takes a token and creates a new ACLTokenEvent.  It creates
// a copy of the passed in ACLToken and empties out the copied tokens SecretID
func NewACLTokenEvent(token *ACLToken) *ACLTokenEvent {
	c := token.Copy()
	c.SecretID = ""

	return &ACLTokenEvent{
		ACLToken: c,
		secretID: token.SecretID,
	}
}

func (a *ACLTokenEvent) SecretID() string {
	return a.secretID
}

// VariableEvent holds the metadata of a newly upserted or deleted variable.
// It deliberately carries no variable data, neither decrypted nor encrypted,
// nor the ID of the key the data is encrypted with.
type VariableEvent struct {
	Variable *VariableMetadata
}

// NewVariableEvent returns a VariableEvent with a copy of the metadata of
// the given variable.
func NewVariableEvent(v *VariableEncrypted) *VariableEvent {
	meta := v.VariableMetadata
	return &VariableEvent{Variable: &meta}
}

type ACLPolicyEvent struct {
	ACLPolicy *ACLPolicy
}

// ACLRoleStreamEvent holds a newly updated or deleted ACL role to be used as an
// event within the event stream.
type ACLRoleStreamEvent struct {
	ACLRole *ACLRole
}

// ACLAuthMethodEvent holds a newly updated or deleted ACL auth method to be
// used as an event in the event stream. It has no client secret.
type ACLAuthMethodEvent struct {
	AuthMethod *ACLAuthMethod
}

// ACLBindingRuleEvent holds a newly updated or deleted ACL binding rule to be
// used as an event in the event stream.
type ACLBindingRuleEvent struct {
	ACLBindingRule *ACLBindingRule
}

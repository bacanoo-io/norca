// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
)

var MsgTypeEvents = map[structs.MessageType]string{
	structs.NodeRegisterRequestType:                      structs.TypeNodeRegistration,
	structs.NodeDeregisterRequestType:                    structs.TypeNodeDeregistration,
	structs.UpsertNodeEventsType:                         structs.TypeNodeEvent,
	structs.NodePoolUpsertRequestType:                    structs.TypeNodePoolUpserted,
	structs.NodePoolDeleteRequestType:                    structs.TypeNodePoolDeleted,
	structs.EvalUpdateRequestType:                        structs.TypeEvalUpdated,
	structs.EvalDeleteRequestType:                        structs.TypeEvalUpdated, // of the job; what is deleted has its own type
	structs.AllocClientUpdateRequestType:                 structs.TypeAllocationUpdated,
	structs.JobRegisterRequestType:                       structs.TypeJobRegistered,
	structs.NodeUpdateStatusRequestType:                  structs.TypeNodeEvent,
	structs.JobDeregisterRequestType:                     structs.TypeJobDeregistered,
	structs.JobBatchDeregisterRequestType:                structs.TypeJobBatchDeregistered,
	structs.AllocUpdateDesiredTransitionRequestType:      structs.TypeAllocationUpdateDesiredStatus,
	structs.NodeUpdateEligibilityRequestType:             structs.TypeNodeDrain,
	structs.NodeUpdateDrainRequestType:                   structs.TypeNodeDrain,
	structs.BatchNodeUpdateDrainRequestType:              structs.TypeNodeDrain,
	structs.DeploymentStatusUpdateRequestType:            structs.TypeDeploymentUpdate,
	structs.DeploymentPromoteRequestType:                 structs.TypeDeploymentPromotion,
	structs.DeploymentAllocHealthRequestType:             structs.TypeDeploymentAllocHealth,
	structs.DeploymentDeleteRequestType:                  structs.TypeDeploymentDeleted,
	structs.ApplyPlanResultsRequestType:                  structs.TypePlanResult,
	structs.ACLTokenDeleteRequestType:                    structs.TypeACLTokenDeleted,
	structs.ACLTokenUpsertRequestType:                    structs.TypeACLTokenUpserted,
	structs.ACLTokenBootstrapRequestType:                 structs.TypeACLTokenUpserted,
	structs.ACLPolicyDeleteRequestType:                   structs.TypeACLPolicyDeleted,
	structs.ACLPolicyUpsertRequestType:                   structs.TypeACLPolicyUpserted,
	structs.ACLRolesDeleteByIDRequestType:                structs.TypeACLRoleDeleted,
	structs.ACLRolesUpsertRequestType:                    structs.TypeACLRoleUpserted,
	structs.ACLAuthMethodsUpsertRequestType:              structs.TypeACLAuthMethodUpserted,
	structs.ACLAuthMethodsDeleteRequestType:              structs.TypeACLAuthMethodDeleted,
	structs.ACLBindingRulesUpsertRequestType:             structs.TypeACLBindingRuleUpserted,
	structs.ACLBindingRulesDeleteRequestType:             structs.TypeACLBindingRuleDeleted,
	structs.ServiceRegistrationUpsertRequestType:         structs.TypeServiceRegistration,
	structs.ServiceRegistrationDeleteByIDRequestType:     structs.TypeServiceDeregistration,
	structs.ServiceRegistrationDeleteByNodeIDRequestType: structs.TypeServiceDeregistration,
	structs.VarApplyStateRequestType:                     structs.TypeVariableUpserted,
	structs.AdmissionPolicyUpsertRequestType:             structs.TypeAdmissionPolicyUpserted,
	structs.AdmissionPolicyDeleteRequestType:             structs.TypeAdmissionPolicyDeleted,
	structs.AllocEvictRequestType:                        structs.TypeAllocationEvicted,
	structs.ObjectKindUpsertRequestType:                  structs.TypeObjectKindUpserted,
	structs.ObjectKindDeleteRequestType:                  structs.TypeObjectKindDeleted,
	structs.CustomObjectUpsertRequestType:                structs.TypeCustomObjectUpserted,
	structs.CustomObjectDeleteRequestType:                structs.TypeCustomObjectDeleted,
	// The deletion of a namespace publishes the objects deleted with it (the
	// ended operations of Rigger). The events of the namespace and of the
	// other rows that go with it set their own type.
	structs.NamespaceDeleteRequestType:          structs.TypeCustomObjectDeleted,
	structs.CustomObjectEventsRequestType:       structs.TypeCustomObjectEventRecorded,
	structs.BackupUpsertRequestType:             structs.TypeBackupUpdated,
	structs.BackupDeleteRequestType:             structs.TypeBackupDeleted,
	structs.BackupRestoreUpsertRequestType:      structs.TypeBackupRestoreFinished,
	structs.NetworkPolicyUpsertRequestType:      structs.TypeNetworkPolicyUpserted,
	structs.NetworkPolicyDeleteRequestType:      structs.TypeNetworkPolicyDeleted,
	structs.AdminNetworkPolicyUpsertRequestType: structs.TypeAdminNetworkPolicyUpserted,
	structs.AdminNetworkPolicyDeleteRequestType: structs.TypeAdminNetworkPolicyDeleted,
	structs.SecretApplyRequestType:              structs.TypeSecretUpserted,
	structs.SecretPurgeRequestType:              structs.TypeSecretDeleted,
	structs.SecretEngineApplyRequestType:        structs.TypeSecretEngineUpserted,
	structs.SecretEnginePurgeRequestType:        structs.TypeSecretEngineDeleted,
	structs.SecretLeaseApplyRequestType:         structs.TypeSecretLeaseRenewed,
	structs.SecretLeasePurgeRequestType:         structs.TypeSecretLeaseDeleted,
	structs.RestoreReconcileRequestType:         structs.TypeBackupRestoreReconciled,
	structs.NodeResyncRequestType:               structs.TypeNodeResyncRequired,
	structs.PeriodicLaunchSkipRequestType:       structs.TypePeriodicLaunchSkipped,
}

func eventsFromChanges(tx ReadTxn, changes Changes) *structs.Events {
	// Quota events carry their own type, independent of the message type.
	quotaEvents := quotaEventsFromChanges(tx, changes)

	eventType, ok := MsgTypeEvents[changes.MsgType]
	if !ok {
		if len(quotaEvents) == 0 {
			return nil
		}
		return &structs.Events{Index: changes.Index, Events: quotaEvents}
	}

	var events []structs.Event
	for _, change := range changes.Changes {
		if event, ok := eventFromChange(change); ok {
			// A change may set its own type when one message type covers
			// several kinds of modification (e.g. variable set and delete).
			if event.Type == "" {
				event.Type = eventType
				// Norca: the node resync mark writes the node (the default
				// type), the allocations marked lost and the evaluations of
				// their jobs.
				if changes.MsgType == structs.NodeResyncRequestType {
					switch {
					case change.Table == TableAllocs:
						event.Type = structs.TypeAllocationUpdated
					case change.Table == "evals":
						event.Type = structs.TypeEvalUpdated
					}
				}
			}
			event.Index = changes.Index
			events = append(events, event)

			// Norca: the registration or the heartbeat that completes a
			// resync also publishes the completion beside its own event.
			completing := changes.MsgType == structs.NodeRegisterRequestType ||
				changes.MsgType == structs.NodeUpdateStatusRequestType
			if completing && change.Table == "nodes" {
				before, _ := change.Before.(*structs.Node)
				after, _ := change.After.(*structs.Node)
				if before != nil && before.Resync != nil && after != nil && after.Resync == nil {
					completed := event
					completed.Type = structs.TypeNodeResyncCompleted
					events = append(events, completed)
				}
			}
		}
	}
	// Norca: a job version written without the job (events_norca.go) has a
	// type of its own.
	for _, event := range versionOnlyJobEvents(changes) {
		event.Index = changes.Index
		events = append(events, event)
	}
	if changes.MsgType == structs.PeriodicLaunchSkipRequestType {
		events = append(events, skippedLaunchEvents(tx, changes)...)
	}
	events = append(events, quotaEvents...)

	return &structs.Events{Index: changes.Index, Events: events}
}

func eventFromChange(change memdb.Change) (structs.Event, bool) {
	if change.Deleted() {
		switch change.Table {
		case "acl_token":
			before, ok := change.Before.(*structs.ACLToken)
			if !ok {
				return structs.Event{}, false
			}

			return structs.Event{
				Topic:   structs.TopicACLToken,
				Key:     before.AccessorID,
				Payload: structs.NewACLTokenEvent(before),
			}, true
		case "acl_policy":
			before, ok := change.Before.(*structs.ACLPolicy)
			if !ok {
				return structs.Event{}, false
			}
			return structs.Event{
				Topic: structs.TopicACLPolicy,
				Key:   before.Name,
				Payload: &structs.ACLPolicyEvent{
					ACLPolicy: before,
				},
			}, true
		case TableACLRoles:
			before, ok := change.Before.(*structs.ACLRole)
			if !ok {
				return structs.Event{}, false
			}
			return structs.Event{
				Topic:      structs.TopicACLRole,
				Key:        before.ID,
				FilterKeys: []string{before.Name},
				Payload: &structs.ACLRoleStreamEvent{
					ACLRole: before,
				},
			}, true
		case TableACLAuthMethods:
			before, ok := change.Before.(*structs.ACLAuthMethod)
			if !ok {
				return structs.Event{}, false
			}
			return structs.Event{
				Topic: structs.TopicACLAuthMethod,
				Key:   before.Name,
				Payload: &structs.ACLAuthMethodEvent{
					AuthMethod: before.WithoutSecret(),
				},
			}, true
		case TableACLBindingRules:
			before, ok := change.Before.(*structs.ACLBindingRule)
			if !ok {
				return structs.Event{}, false
			}
			return structs.Event{
				Topic:      structs.TopicACLBindingRule,
				Key:        before.ID,
				FilterKeys: []string{before.AuthMethod},
				Payload: &structs.ACLBindingRuleEvent{
					ACLBindingRule: before,
				},
			}, true
		case "evals", "allocs", "deployment":
			return deletionEventFromChange(change)
		case "jobs":
			// A purged (or garbage collected) job: the event carries the
			// last known version of the job.
			before, ok := change.Before.(*structs.Job)
			if !ok {
				return structs.Event{}, false
			}
			return structs.Event{
				Topic:     structs.TopicJob,
				Key:       before.ID,
				Namespace: before.Namespace,
				Payload: &structs.JobEvent{
					Job: before,
				},
			}, true
		case "nodes":
			before, ok := change.Before.(*structs.Node)
			if !ok {
				return structs.Event{}, false
			}

			before = before.Sanitize()
			return structs.Event{
				Topic: structs.TopicNode,
				Key:   before.ID,
				Payload: &structs.NodeStreamEvent{
					Node: before,
				},
			}, true
		case TableNodePools:
			before, ok := change.Before.(*structs.NodePool)
			if !ok {
				return structs.Event{}, false
			}
			return structs.Event{
				Topic: structs.TopicNodePool,
				Key:   before.Name,
				Payload: &structs.NodePoolEvent{
					NodePool: before,
				},
			}, true
		case TableServiceRegistrations:
			before, ok := change.Before.(*structs.ServiceRegistration)
			if !ok {
				return structs.Event{}, false
			}
			// without the credentials of external checks
			before = before.Sanitize()
			return structs.Event{
				Topic: structs.TopicService,
				Type:  structs.TypeServiceDeregistration,
				Key:   before.ID,
				FilterKeys: []string{
					before.JobID,
					before.ServiceName,
				},
				Namespace: before.Namespace,
				Payload: &structs.ServiceRegistrationStreamEvent{
					Service: before,
				},
			}, true
		case TableVariables:
			before, ok := change.Before.(*structs.VariableEncrypted)
			if !ok {
				return structs.Event{}, false
			}
			return variableEvent(structs.TypeVariableDeleted, before), true
		case TableAdmissionPolicies:
			return admissionPolicyEventFromChange(change)
		case TableObjectKinds, TableCustomObjects:
			return objectEventFromChange(change)
		case TableBackups:
			return backupEventFromChange(change)
		case TableServiceIntentions:
			return serviceIntentionEventFromChange(change)
		case TableNetworkPolicies, TableAdminNetworkPolicies:
			return networkPolicyEventFromChange(change)
		case TableSecrets:
			return secretEventFromChange(change)
		case TableSecretEngines, TableSecretLeases:
			return secretEngineEventFromChange(change)
		}
		// Norca: the tables of tableEventFuncs (events_norca.go).
		return tableEventFromChange(change)
	}

	switch change.Table {
	case "acl_token":
		after, ok := change.After.(*structs.ACLToken)
		if !ok {
			return structs.Event{}, false
		}

		return structs.Event{
			Topic:   structs.TopicACLToken,
			Key:     after.AccessorID,
			Payload: structs.NewACLTokenEvent(after),
		}, true
	case "acl_policy":
		after, ok := change.After.(*structs.ACLPolicy)
		if !ok {
			return structs.Event{}, false
		}
		return structs.Event{
			Topic: structs.TopicACLPolicy,
			Key:   after.Name,
			Payload: &structs.ACLPolicyEvent{
				ACLPolicy: after,
			},
		}, true
	case TableACLRoles:
		after, ok := change.After.(*structs.ACLRole)
		if !ok {
			return structs.Event{}, false
		}
		return structs.Event{
			Topic:      structs.TopicACLRole,
			Key:        after.ID,
			FilterKeys: []string{after.Name},
			Payload: &structs.ACLRoleStreamEvent{
				ACLRole: after,
			},
		}, true
	case TableACLAuthMethods:
		after, ok := change.After.(*structs.ACLAuthMethod)
		if !ok {
			return structs.Event{}, false
		}
		return structs.Event{
			Topic: structs.TopicACLAuthMethod,
			Key:   after.Name,
			Payload: &structs.ACLAuthMethodEvent{
				AuthMethod: after.WithoutSecret(),
			},
		}, true
	case TableACLBindingRules:
		after, ok := change.After.(*structs.ACLBindingRule)
		if !ok {
			return structs.Event{}, false
		}
		return structs.Event{
			Topic:      structs.TopicACLBindingRule,
			Key:        after.ID,
			FilterKeys: []string{after.AuthMethod},
			Payload: &structs.ACLBindingRuleEvent{
				ACLBindingRule: after,
			},
		}, true
	case "evals":
		after, ok := change.After.(*structs.Evaluation)
		if !ok {
			return structs.Event{}, false
		}
		return structs.Event{
			Topic: structs.TopicEvaluation,
			Key:   after.ID,
			FilterKeys: []string{
				after.JobID,
				after.DeploymentID,
			},
			Namespace: after.Namespace,
			Payload: &structs.EvaluationEvent{
				Evaluation: after,
			},
		}, true
	case "allocs":
		after, ok := change.After.(*structs.Allocation)
		if !ok {
			return structs.Event{}, false
		}
		alloc := after.Copy()

		filterKeys := []string{
			alloc.JobID,
			alloc.DeploymentID,
		}

		// remove job info to help keep size of alloc event down
		alloc.Job = nil

		return structs.Event{
			Topic:      structs.TopicAllocation,
			Key:        after.ID,
			FilterKeys: filterKeys,
			Namespace:  after.Namespace,
			Payload: &structs.AllocationEvent{
				Allocation: alloc,
			},
		}, true
	case "jobs":
		after, ok := change.After.(*structs.Job)
		if !ok {
			return structs.Event{}, false
		}
		return structs.Event{
			Topic:     structs.TopicJob,
			Key:       after.ID,
			Namespace: after.Namespace,
			Payload: &structs.JobEvent{
				Job: after,
			},
		}, true
	case "nodes":
		after, ok := change.After.(*structs.Node)
		if !ok {
			return structs.Event{}, false
		}

		after = after.Sanitize()
		return structs.Event{
			Topic: structs.TopicNode,
			Key:   after.ID,
			Payload: &structs.NodeStreamEvent{
				Node: after,
			},
		}, true
	case TableNodePools:
		after, ok := change.After.(*structs.NodePool)
		if !ok {
			return structs.Event{}, false
		}
		return structs.Event{
			Topic: structs.TopicNodePool,
			Key:   after.Name,
			Payload: &structs.NodePoolEvent{
				NodePool: after,
			},
		}, true
	case "deployment":
		after, ok := change.After.(*structs.Deployment)
		if !ok {
			return structs.Event{}, false
		}
		return structs.Event{
			Topic:      structs.TopicDeployment,
			Key:        after.ID,
			Namespace:  after.Namespace,
			FilterKeys: []string{after.JobID},
			Payload: &structs.DeploymentEvent{
				Deployment: after,
			},
		}, true
	case TableServiceRegistrations:
		after, ok := change.After.(*structs.ServiceRegistration)
		if !ok {
			return structs.Event{}, false
		}
		// without the credentials of external checks
		after = after.Sanitize()
		// Norca: not the type of the request. An external service stays when it
		// loses the node that runs its checks.
		return structs.Event{
			Topic: structs.TopicService,
			Type:  structs.TypeServiceRegistration,
			Key:   after.ID,
			FilterKeys: []string{
				after.JobID,
				after.ServiceName,
			},
			Namespace: after.Namespace,
			Payload: &structs.ServiceRegistrationStreamEvent{
				Service: after,
			},
		}, true
	case TableVariables:
		after, ok := change.After.(*structs.VariableEncrypted)
		if !ok {
			return structs.Event{}, false
		}
		return variableEvent(structs.TypeVariableUpserted, after), true
	case TableAdmissionPolicies:
		return admissionPolicyEventFromChange(change)
	case TableObjectKinds, TableCustomObjects, TableObjectEvents:
		return objectEventFromChange(change)
	case TableBackups, TableBackupRestores:
		return backupEventFromChange(change)
	case TableServiceIntentions:
		return serviceIntentionEventFromChange(change)
	case TableNetworkPolicies, TableAdminNetworkPolicies:
		return networkPolicyEventFromChange(change)
	case TableSecrets:
		return secretEventFromChange(change)
	case TableSecretEngines, TableSecretLeases:
		return secretEngineEventFromChange(change)
	}

	// Norca: the tables of tableEventFuncs (events_norca.go).
	return tableEventFromChange(change)
}

// variableEvent builds the event of a variable change. Only the metadata is
// published; the encrypted data and key ID never leave the state store.
func variableEvent(eventType string, v *structs.VariableEncrypted) structs.Event {
	return structs.Event{
		Topic:     structs.TopicVariables,
		Type:      eventType,
		Key:       v.Path,
		Namespace: v.Namespace,
		Payload:   structs.NewVariableEvent(v),
	}
}

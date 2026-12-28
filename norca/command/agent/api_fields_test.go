// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// apiAndStructs are the objects and answers of the HTTP API as the Go client has
// them and as the servers have them. What they consist of is compared with them.
// Most requests are not here: the servers' form of them has fields for the way
// between the servers.
var apiAndStructs = [][2]any{
	{api.ACLAuthMethod{}, structs.ACLAuthMethod{}},
	{api.ACLBindingRule{}, structs.ACLBindingRule{}},
	{api.ACLBindingRuleListStub{}, structs.ACLBindingRuleListStub{}},
	{api.ACLPolicy{}, structs.ACLPolicy{}},
	{api.ACLPolicyListStub{}, structs.ACLPolicyListStub{}},
	{api.ACLRole{}, structs.ACLRole{}},
	{api.ACLRoleListStub{}, structs.ACLRoleListStub{}},
	{api.ACLToken{}, structs.ACLToken{}},
	{api.ACLTokenListStub{}, structs.ACLTokenListStub{}},
	{api.AdminNetworkPolicy{}, structs.AdminNetworkPolicy{}},
	{api.AdmissionPolicy{}, structs.AdmissionPolicy{}},
	{api.AllocEvictResponse{}, structs.AllocEvictResponse{}},
	{api.Allocation{}, structs.Allocation{}},
	{api.AllocationListStub{}, structs.AllocListStub{}},
	{api.BackupContents{}, structs.BackupContents{}},
	{api.BackupDiff{}, structs.BackupDiff{}},
	{api.BackupObject{}, structs.BackupObject{}},
	{api.BackupRestore{}, structs.BackupRestore{}},
	{api.BackupRestorePreview{}, structs.BackupRestorePreview{}},
	{api.BackupScheduleStatus{}, structs.BackupScheduleStatus{}},
	{api.BusStatus{}, structs.BusStatus{}},
	{api.CDCConsumer{}, structs.CDCConsumer{}},
	{api.CSIPlugin{}, structs.CSIPlugin{}},
	{api.CSIPluginListStub{}, structs.CSIPluginListStub{}},
	{api.CSISnapshotListResponse{}, structs.CSISnapshotListResponse{}},
	{api.CSIVolume{}, structs.CSIVolume{}},
	{api.CSIVolumeListStub{}, structs.CSIVolListStub{}},
	{api.CSIVolumeRegisterRequest{}, structs.CSIVolumeRegisterRequest{}},
	{api.CertificateAuthority{}, structs.CertificateAuthority{}},
	{api.CertificateRevocation{}, structs.CertificateRevocation{}},
	{api.CustomObject{}, structs.CustomObject{}},
	{api.Deployment{}, structs.Deployment{}},
	{api.DisruptionStatus{}, structs.DisruptionStatus{}},
	{api.Evaluation{}, structs.Evaluation{}},
	{api.Job{}, structs.Job{}},
	{api.JobDeregisterResponse{}, structs.JobDeregisterResponse{}},
	{api.JobDispatchResponse{}, structs.JobDispatchResponse{}},
	{api.JobListStub{}, structs.JobListStub{}},
	{api.JobPlanResponse{}, structs.JobPlanResponse{}},
	{api.JobRegisterResponse{}, structs.JobRegisterResponse{}},
	{api.JobStabilityResponse{}, structs.JobStabilityResponse{}},
	{api.JobSubmission{}, structs.JobSubmission{}},
	{api.JobSummary{}, structs.JobSummary{}},
	{api.JobValidateResponse{}, structs.JobValidateResponse{}},
	{api.MTLSLinkCA{}, structs.MTLSLinkCA{}},
	{api.MTLSRoots{}, structs.MTLSRootsResponse{}},
	{api.Namespace{}, structs.Namespace{}},
	{api.NamespaceCapabilities{}, structs.NamespaceCapabilities{}},
	{api.NetworkPolicy{}, structs.NetworkPolicy{}},
	{api.NetworkPolicyAllocStatus{}, structs.NetworkPolicyAllocStatus{}},
	{api.Node{}, structs.Node{}},
	{api.NodeDrainPlan{}, structs.NodeDrainPlan{}},
	{api.NodeListStub{}, structs.NodeListStub{}},
	{api.NodePool{}, structs.NodePool{}},
	{api.ObjectEvent{}, structs.ObjectEvent{}},
	{api.ObjectKind{}, structs.ObjectKind{}},
	{api.ObjectKindMigrationReport{}, structs.ObjectKindMigrationReport{}},
	{api.ObjectScale{}, structs.ObjectScale{}},
	{api.OneTimeToken{}, structs.OneTimeToken{}},
	{api.QuotaSpec{}, structs.QuotaSpec{}},
	{api.QuotaUsage{}, structs.QuotaUsage{}},
	{api.RebalancerMoveResult{}, structs.RebalancerMoveResult{}},
	{api.RebalancerPlan{}, structs.RebalancerPlan{}},
	{api.RebalancerStatus{}, structs.RebalancerStatus{}},
	{api.Release{}, structs.Release{}},
	{api.ReleaseApplyResponse{}, structs.ReleaseApplyResponse{}},
	{api.ReleaseDriftResponse{}, structs.ReleaseDriftResponse{}},
	{api.ReleaseResource{}, structs.ReleaseResource{}},
	{api.ReleaseRevision{}, structs.ReleaseRevision{}},
	{api.RiggerStackRecord{}, structs.RiggerStackRecord{}},
	{api.RootKeyMeta{}, structs.RootKeyMeta{}},
	{api.ScalingPolicyListStub{}, structs.ScalingPolicyListStub{}},
	{api.ScalingPolicyStatus{}, structs.ScalingPolicyStatus{}},
	{api.SchedulerConfigurationResponse{}, structs.SchedulerConfigurationResponse{}},
	{api.SealInfo{}, structs.SealInfo{}},
	{api.SealStatusResponse{}, structs.SealStatusResponse{}},
	{api.Secret{}, structs.Secret{}},
	{api.SecretEngine{}, structs.SecretEngine{}},
	{api.ServiceIntention{}, structs.ServiceIntention{}},
	{api.ServiceRegistration{}, structs.ServiceRegistration{}},
	{api.ServiceRegistrationListStub{}, structs.ServiceRegistrationListStub{}},
	{api.TaskGroupScaleStatus{}, structs.TaskGroupScaleStatus{}},
	{api.Variable{}, structs.VariableDecrypted{}},
}

// onlyOnOneSide are the fields that only one side has, with the reason.
var onlyOnOneSide = map[string]string{
	"ACLAuthMethod.Hash":          "the servers find changes with it",
	"ACLBindingRule.Hash":         "the servers find changes with it",
	"ACLBindingRuleListStub.Hash": "the servers find changes with it",
	"ACLPolicy.Hash":              "the servers find changes with it",
	"ACLPolicyListStub.Hash":      "the servers find changes with it",
	"ACLRole.Hash":                "the servers find changes with it",
	"ACLRoleListStub.Hash":        "the servers find changes with it",
	"ACLToken.Hash":               "the servers find changes with it",
	"ACLTokenListStub.Hash":       "the servers find changes with it",
	"Namespace.Hash":              "the servers find changes with it",
	"NodePool.Hash":               "the servers find changes with it",
	"QuotaSpec.Hash":              "the servers find changes with it",

	"CertificateAuthority.SigningKey":   "key material, or the key that encrypts it",
	"CertificateAuthority.SigningKeyID": "key material, or the key that encrypts it",
	"MTLSLinkCA.KeyID":                  "key material, or the key that encrypts it",
	"MTLSLinkCA.PendingKey":             "key material, or the key that encrypts it",
	"MTLSLinkCA.SigningKey":             "key material, or the key that encrypts it",
	"MTLSRoot.SigningKey":               "key material, or the key that encrypts it",
	"MTLSRoot.SigningKeyID":             "key material, or the key that encrypts it",
	"SealInfo.KeyCheck":                 "key material, or the key that encrypts it",
	"SealRewrap.Keys":                   "key material, or the key that encrypts it",

	"Evaluation.LeaderACL": "a secret of a server or a node",
	"Node.SecretID":        "a secret of a server or a node",

	"RiggerStackRecord.ValuesHash":  "removed from what the servers answer",
	"RiggerStackSecret.ModifyIndex": "removed from what the servers answer",

	"AllocatedResources.TaskLifecycles": "notes of the servers for the scheduling",
	"Allocation.AllocStates":            "notes of the servers for the scheduling",
	"Job.WorkVersions":                  "notes of the servers for the scheduling",
	"Node.ComputedClass":                "notes of the servers for the scheduling",
	"Node.LastAllocUpdateIndex":         "notes of the servers for the scheduling",
	"Node.LastMissedHeartbeatIndex":     "notes of the servers for the scheduling",
	"NodeResources.NodeNetworks":        "notes of the servers for the scheduling",
	"NodeResync.Reported":               "notes of the servers for the scheduling",
	"Service.Namespace":                 "notes of the servers for the scheduling",

	"Allocation.SigningKeyID": "of the identities, which are not in the answer",

	"Allocation.SharedResources": "replaced by AllocatedResources",

	"JobDeregisterResponse.VolumeEvalID":    "no server sets it",
	"JobDeregisterResponse.VolumeEvalIndex": "no server sets it",

	"ACLPolicy.RulesJSON": "the client has it as Rules",

	"ReleaseRevisionSpec.content": "the client has it decoded, as Resources",

	"ReleaseAutopilotSettings.CreateIndex": "belongs to the stored configuration, not to that in a release",
	"ReleaseAutopilotSettings.ModifyIndex": "belongs to the stored configuration, not to that in a release",

	"CSIVolume.Allocations": "added when an answer is encoded (structs/extensions.go)",
	"Node.Drain":            "added when an answer is encoded (structs/extensions.go)",

	"ConsulExposeConfig.Path":       "only in a job file, and translated from there",
	"ConsulGatewayBindAddress.Name": "only in a job file, and translated from there",
	"ConsulProxy.ExposeConfig":      "only in a job file, and translated from there",
	"Job.Migrate":                   "only in a job file, and translated from there",
	"Job.Reschedule":                "only in a job file, and translated from there",
	"Service.CheckRestart":          "only in a job file, and translated from there",
	"Service.Expose":                "only in a job file, and translated from there",

	"ExternalService.Declared": "the agent translates it",
	"ExternalService.NodeID":   "the agent translates it",

	"Allocation.Services":                 "never set, as its comment says",
	"JobStabilityResponse.JobModifyIndex": "never set, as its comment says",
	"LogConfig.Enabled":                   "not used, as its comment says",
	"ScalingPolicy.Namespace":             "never set, as its comment says",
	"ServiceCheck.Advertise":              "not used, as its comment says",
	"TaskEvent.DiskSize":                  "never set, as its comment says",
}

// A field that a server sends and the Go client does not have is lost without a
// word for everyone who uses the client, and so is one that the client sends and
// the servers do not have. A new field is in both, or here with the reason.
func TestAPI_HasFieldsOfStructs(t *testing.T) {
	ci.Parallel(t)

	c := fieldComparison{seen: map[[2]reflect.Type]bool{}, differences: map[string]string{}}
	for _, pair := range apiAndStructs {
		a := reflect.TypeOf(pair[0])
		c.compare(a.Name(), a, reflect.TypeOf(pair[1]))
	}

	var wrong []string
	for field, difference := range c.differences {
		if _, ok := onlyOnOneSide[field]; !ok {
			wrong = append(wrong, field+": "+difference)
		}
	}
	for field := range onlyOnOneSide {
		if _, ok := c.differences[field]; !ok {
			wrong = append(wrong, field+": no longer an exception")
		}
	}
	slices.Sort(wrong)
	must.SliceEmpty(t, wrong, must.Sprint("\n"+strings.Join(wrong, "\n")))
}

type fieldComparison struct {
	seen        map[[2]reflect.Type]bool
	differences map[string]string
}

// compare notes how the JSON of the type of the client differs from that of the
// servers. path is where the types are.
func (c *fieldComparison) compare(path string, a, s reflect.Type) {
	for a.Kind() == reflect.Pointer {
		a = a.Elem()
	}
	for s.Kind() == reflect.Pointer {
		s = s.Elem()
	}
	if a == s || a.Kind() == reflect.Interface || s.Kind() == reflect.Interface {
		return
	}
	if jsonKind(a) != jsonKind(s) {
		c.differences[path] = fmt.Sprintf("%s in api, %s in structs", a, s)
		return
	}
	switch a.Kind() {
	case reflect.Slice, reflect.Map:
		c.compare(path+"[]", a.Elem(), s.Elem())
	case reflect.Struct:
		if a == reflect.TypeFor[time.Time]() || c.seen[[2]reflect.Type{a, s}] {
			return
		}
		c.seen[[2]reflect.Type{a, s}] = true
		apiFields, structsFields := jsonFields(a), jsonFields(s)
		for name, field := range apiFields {
			if other, ok := structsFields[name]; ok {
				c.compare(a.Name()+"."+name, field, other)
			} else {
				c.differences[a.Name()+"."+name] = "only in api"
			}
		}
		for name := range structsFields {
			if _, ok := apiFields[name]; !ok {
				c.differences[a.Name()+"."+name] = "only in structs"
			}
		}
	}
}

// jsonFields returns the fields of a struct by their names in JSON. The meta data
// of a request or an answer is not in the JSON of the HTTP API.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	fields := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("codec")
		if tag == "" {
			tag = f.Tag.Get("json")
		}
		name, _, _ := strings.Cut(tag, ",")
		switch {
		case name == "-" || !f.IsExported():
		case name != "":
			fields[name] = f.Type
		case !f.Anonymous:
			fields[f.Name] = f.Type
		case !slices.Contains([]string{"QueryOptions", "WriteRequest", "QueryMeta", "WriteMeta"}, f.Name):
			embedded := f.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			for name, typ := range jsonFields(embedded) {
				if _, ok := fields[name]; !ok {
					fields[name] = typ
				}
			}
		}
	}
	return fields
}

// jsonKind returns what a value of the type is in JSON.
func jsonKind(t reflect.Type) string {
	switch {
	case t.ConvertibleTo(reflect.TypeFor[int64]()) && t.Kind() != reflect.String:
		return "number"
	default:
		return t.Kind().String()
	}
}

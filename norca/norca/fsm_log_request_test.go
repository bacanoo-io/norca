// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
	"github.com/kr/pretty"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// logRequests has the request of each message type that the FSM applies.
var logRequests = map[structs.MessageType]any{
	structs.NodeRegisterRequestType:                      structs.NodeRegisterRequest{},
	structs.NodeDeregisterRequestType:                    structs.NodeDeregisterRequest{},
	structs.NodeUpdateStatusRequestType:                  structs.NodeUpdateStatusRequest{},
	structs.NodeUpdateDrainRequestType:                   structs.NodeUpdateDrainRequest{},
	structs.JobRegisterRequestType:                       structs.JobRegisterRequest{},
	structs.JobDeregisterRequestType:                     structs.JobDeregisterRequest{},
	structs.EvalUpdateRequestType:                        structs.EvalUpdateRequest{},
	structs.EvalDeleteRequestType:                        structs.EvalReapRequest{},
	structs.AllocUpdateRequestType:                       structs.AllocUpdateRequest{},
	structs.AllocClientUpdateRequestType:                 structs.AllocUpdateRequest{},
	structs.ReconcileJobSummariesRequestType:             structs.JobSummariesReconcileRequest{},
	structs.VaultAccessorRegisterRequestType:             structs.VaultAccessorsRequest{},
	structs.VaultAccessorDeregisterRequestType:           structs.VaultAccessorsRequest{},
	structs.ApplyPlanResultsRequestType:                  structs.ApplyPlanResultsRequest{},
	structs.DeploymentStatusUpdateRequestType:            structs.DeploymentStatusUpdateRequest{},
	structs.DeploymentPromoteRequestType:                 structs.ApplyDeploymentPromoteRequest{},
	structs.DeploymentAllocHealthRequestType:             structs.ApplyDeploymentAllocHealthRequest{},
	structs.DeploymentDeleteRequestType:                  structs.DeploymentDeleteRequest{},
	structs.JobStabilityRequestType:                      structs.JobStabilityRequest{},
	structs.ACLPolicyUpsertRequestType:                   structs.ACLPolicyUpsertRequest{},
	structs.ACLPolicyDeleteRequestType:                   structs.ACLPolicyDeleteRequest{},
	structs.ACLTokenUpsertRequestType:                    structs.ACLTokenUpsertRequest{},
	structs.ACLTokenDeleteRequestType:                    structs.ACLTokenDeleteRequest{},
	structs.ACLTokenBootstrapRequestType:                 structs.ACLTokenBootstrapRequest{},
	structs.AutopilotRequestType:                         structs.AutopilotSetConfigRequest{},
	structs.UpsertNodeEventsType:                         structs.EmitNodeEventsRequest{},
	structs.JobBatchDeregisterRequestType:                structs.JobBatchDeregisterRequest{},
	structs.AllocUpdateDesiredTransitionRequestType:      structs.AllocUpdateDesiredTransitionRequest{},
	structs.NodeUpdateEligibilityRequestType:             structs.NodeUpdateEligibilityRequest{},
	structs.BatchNodeUpdateDrainRequestType:              structs.BatchNodeUpdateDrainRequest{},
	structs.SchedulerConfigRequestType:                   structs.SchedulerSetConfigRequest{},
	structs.NodeBatchDeregisterRequestType:               structs.NodeBatchDeregisterRequest{},
	structs.ClusterMetadataRequestType:                   structs.ClusterMetadata{},
	structs.ServiceIdentityAccessorRegisterRequestType:   structs.SITokenAccessorsRequest{},
	structs.ServiceIdentityAccessorDeregisterRequestType: structs.SITokenAccessorsRequest{},
	structs.CSIVolumeRegisterRequestType:                 structs.CSIVolumeRegisterRequest{},
	structs.CSIVolumeDeregisterRequestType:               structs.CSIVolumeDeregisterRequest{},
	structs.CSIVolumeClaimRequestType:                    structs.CSIVolumeClaimRequest{},
	structs.ScalingEventRegisterRequestType:              structs.ScalingEventRequest{},
	structs.CSIVolumeClaimBatchRequestType:               structs.CSIVolumeClaimBatchRequest{},
	structs.CSIPluginDeleteRequestType:                   structs.CSIPluginDeleteRequest{},
	structs.EventSinkUpsertRequestType:                   struct{}{},
	structs.EventSinkDeleteRequestType:                   struct{}{},
	structs.BatchEventSinkUpdateProgressType:             struct{}{},
	structs.OneTimeTokenUpsertRequestType:                structs.OneTimeToken{},
	structs.OneTimeTokenDeleteRequestType:                structs.OneTimeTokenDeleteRequest{},
	structs.OneTimeTokenExpireRequestType:                structs.OneTimeTokenExpireRequest{},
	structs.ServiceRegistrationUpsertRequestType:         structs.ServiceRegistrationUpsertRequest{},
	structs.ServiceRegistrationDeleteByIDRequestType:     structs.ServiceRegistrationDeleteByIDRequest{},
	structs.ServiceRegistrationDeleteByNodeIDRequestType: structs.ServiceRegistrationDeleteByNodeIDRequest{},
	structs.VarApplyStateRequestType:                     structs.VarApplyStateRequest{},
	structs.RootKeyMetaUpsertRequestType:                 structs.KeyringUpdateRootKeyMetaRequest{},
	structs.RootKeyMetaDeleteRequestType:                 structs.KeyringDeleteRootKeyRequest{},
	structs.ACLRolesUpsertRequestType:                    structs.ACLRolesUpsertRequest{},
	structs.ACLRolesDeleteByIDRequestType:                structs.ACLRolesDeleteByIDRequest{},
	structs.ACLAuthMethodsUpsertRequestType:              structs.ACLAuthMethodUpsertRequest{},
	structs.ACLAuthMethodsDeleteRequestType:              structs.ACLAuthMethodDeleteRequest{},
	structs.ACLBindingRulesUpsertRequestType:             structs.ACLBindingRulesUpsertRequest{},
	structs.ACLBindingRulesDeleteRequestType:             structs.ACLBindingRulesDeleteRequest{},
	structs.NodePoolUpsertRequestType:                    structs.NodePoolUpsertRequest{},
	structs.NodePoolDeleteRequestType:                    structs.NodePoolDeleteRequest{},
	structs.NamespaceUpsertRequestType:                   structs.NamespaceUpsertRequest{},
	structs.NamespaceDeleteRequestType:                   structs.NamespaceDeleteRequest{},
	structs.QuotaSpecUpsertRequestType:                   structs.QuotaSpecUpsertRequest{},
	structs.QuotaSpecDeleteRequestType:                   structs.QuotaSpecDeleteRequest{},
	structs.AdmissionPolicyUpsertRequestType:             structs.AdmissionPolicyUpsertRequest{},
	structs.AdmissionPolicyDeleteRequestType:             structs.AdmissionPolicyDeleteRequest{},
	structs.AllocEvictRequestType:                        structs.AllocEvictRequest{},
	structs.ObjectKindUpsertRequestType:                  structs.ObjectKindUpsertRequest{},
	structs.ObjectKindDeleteRequestType:                  structs.ObjectKindDeleteRequest{},
	structs.CustomObjectUpsertRequestType:                structs.CustomObjectUpsertStateRequest{},
	structs.CustomObjectDeleteRequestType:                structs.CustomObjectDeleteStateRequest{},
	structs.CustomObjectEventsRequestType:                structs.CustomObjectEventsStateRequest{},
	structs.ObjectGCRequestType:                          structs.ObjectGCRequest{},
	structs.BackupUpsertRequestType:                      structs.BackupUpsertRequest{},
	structs.BackupDeleteRequestType:                      structs.BackupDeleteRequest{},
	structs.BackupRestoreUpsertRequestType:               structs.BackupRestoreUpsertRequest{},
	structs.MTLSRootsUpsertRequestType:                   structs.MTLSRootsUpsertRequest{},
	structs.ServiceIntentionUpsertRequestType:            structs.ServiceIntentionUpsertRequest{},
	structs.ServiceIntentionDeleteRequestType:            structs.ServiceIntentionDeleteRequest{},
	structs.NetworkPolicyUpsertRequestType:               structs.NetworkPolicyUpsertRequest{},
	structs.NetworkPolicyDeleteRequestType:               structs.NetworkPolicyDeleteRequest{},
	structs.AdminNetworkPolicyUpsertRequestType:          structs.AdminNetworkPolicyUpsertRequest{},
	structs.AdminNetworkPolicyDeleteRequestType:          structs.AdminNetworkPolicyDeleteRequest{},
	structs.SecretStoreBlobsUpsertRequestType:            structs.SecretStoreBlobsUpsertRequest{},
	structs.SecretStoreBlobsDeleteRequestType:            structs.SecretStoreBlobsDeleteRequest{},
	structs.SealConfigUpsertRequestType:                  structs.SealConfigUpsertRequest{},
	structs.SealRewrapDoneRequestType:                    structs.SealRewrapDoneRequest{},
	structs.SecretApplyRequestType:                       structs.SecretApplyRequest{},
	structs.SecretPurgeRequestType:                       structs.SecretPurgeRequest{},
	structs.SecretEngineApplyRequestType:                 structs.SecretEngineApplyRequest{},
	structs.SecretEnginePurgeRequestType:                 structs.SecretEnginePurgeRequest{},
	structs.SecretLeaseApplyRequestType:                  structs.SecretLeaseApplyRequest{},
	structs.SecretLeasePurgeRequestType:                  structs.SecretLeasePurgeRequest{},
	structs.CertificateAuthoritiesUpsertRequestType:      structs.CertificateAuthoritiesUpsertRequest{},
	structs.RestorePendingRequestType:                    structs.RestorePendingRequest{},
	structs.RestoreReconcileRequestType:                  structs.RestoreReconcileRequest{},
	structs.NodeResyncRequestType:                        structs.NodeResyncRequest{},
	structs.RiggerOperationWriteRequestType:              structs.RiggerOperationWriteRequest{},
	structs.MTLSLinkCAUpsertRequestType:                  structs.MTLSLinkCAUpsertRequest{},
	structs.MTLSLinkCAInstallRequestType:                 structs.MTLSLinkCAUpsertRequest{},
	structs.PeriodicLaunchSkipRequestType:                structs.PeriodicLaunchSkipRequest{},
}

// logRequestID is the string of all fields of the requests, so that the parts of
// all of them belong together: the job of the allocation is the one of the
// registration, and so on.
const logRequestID = "11111111-2222-3333-4444-555555555555"

// requestFiller fills a request: the same value in all fields of a kind, and
// entries in each list and map, one when it is 0. The strings of the second entry
// and of all below it are another ID.
type requestFiller struct {
	entries int
	id      string
	force   bool // leaves out what asks for a check-and-set or a scaling
	yes     bool
	number  int64
	op      structs.VarOp
}

// ofEntry returns the filler of the entry i of a list or a map.
func (r requestFiller) ofEntry(i int) requestFiller {
	if i > 0 {
		r.id = fmt.Sprintf("%.35s%d", logRequestID, i)
	}
	return r
}

func (r requestFiller) fill(v reflect.Value, above ...reflect.Type) {
	switch v.Kind() {
	case reflect.Pointer:
		if slices.Contains(above, v.Type().Elem()) {
			return // a type that holds itself
		}
		v.Set(reflect.New(v.Type().Elem()))
		r.fill(v.Elem(), above...)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(time.Unix(1700000000, 0).UTC()))
			return
		}
		for i := range v.NumField() {
			field := v.Type().Field(i)
			check := field.Type.Kind() == reflect.Pointer || field.Type.Kind() == reflect.Map
			check = check && (field.Name == "CAS" || strings.HasPrefix(field.Name, "Expected")) || field.Name == "ScaleGroup"
			if field.IsExported() && (!check || !r.force) {
				r.fill(v.Field(i), append(slices.Clone(above), v.Type())...)
			}
		}
		if eval, ok := v.Addr().Interface().(*structs.Evaluation); ok {
			eval.Status = structs.EvalStatusPending
			eval.LeaderACL = "" // the state store refuses it
		}
	case reflect.Slice:
		n := max(1, r.entries)
		v.Set(reflect.MakeSlice(v.Type(), n, n))
		for i := range n {
			r.ofEntry(i).fill(v.Index(i), above...)
		}
	case reflect.Array:
		for i := range v.Len() {
			r.fill(v.Index(i), above...)
		}
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		for i := range max(1, r.entries) {
			key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			r.ofEntry(i).fill(key, above...)
			r.ofEntry(i).fill(elem, above...)
			v.SetMapIndex(key, elem)
		}
	case reflect.String:
		v.SetString(cmp.Or(r.id, logRequestID))
		if v.Type() == reflect.TypeFor[structs.VarOp]() {
			v.SetString(string(r.op))
		}
	case reflect.Bool:
		v.SetBool(r.yes)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(r.number)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(r.number))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(r.number))
	}
}

// emptied calls f for each pointer, list and map below v while it is nil. entry
// tells whether the nil is an entry of a list or a map that must have none. The
// fields of a type are done once, although the job of an allocation is another
// value than that of a plan.
func emptied(v reflect.Value, path string, done map[reflect.Type]bool, f func(path string, entry bool)) {
	without := func(v reflect.Value, path string, entry bool, f func(string, bool)) {
		if old := reflect.ValueOf(v.Interface()); !old.IsNil() {
			v.SetZero()
			f(path, entry)
			v.Set(old)
		}
	}
	entries := v.Kind() == reflect.Slice || v.Kind() == reflect.Map
	entries = entries && v.Type().Elem().Kind() == reflect.Pointer
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			emptied(v.Elem(), path, done, f)
		}
	case reflect.Struct:
		if done[v.Type()] {
			return
		}
		done[v.Type()] = true
		for i := range v.NumField() {
			field := v.Type().Field(i)
			if !field.IsExported() {
				continue
			}
			name := strings.TrimPrefix(path+"."+field.Name, ".")
			switch field.Type.Kind() {
			case reflect.Pointer, reflect.Slice, reflect.Map:
				without(v.Field(i), name, false, f)
			}
			if field.Tag.Get("norca") == "nil-entries" {
				emptied(v.Field(i), name, done, func(path string, _ bool) { f(path, false) })
				continue
			}
			emptied(v.Field(i), name, done, f)
		}
	case reflect.Slice:
		for i := range v.Len() {
			name := path + "[" + strconv.Itoa(i) + "]"
			if entries {
				without(v.Index(i), name, true, f)
			}
			emptied(v.Index(i), name, done, f)
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			// The entry is a copy, which is written back for each call.
			entry := reflect.New(v.Type().Elem()).Elem()
			entry.Set(v.MapIndex(key))
			f := func(path string, isEntry bool) { v.SetMapIndex(key, entry); f(path, isEntry) }
			name := fmt.Sprintf("%s[%q]", path, fmt.Sprint(key))
			if entries {
				without(entry, name, true, f)
			}
			emptied(entry, name, done, f)
			v.SetMapIndex(key, entry)
		}
	}
}

// logRequestFSM returns an FSM. With seeded, its state has an object of each table
// that the filled requests refer to.
func logRequestFSM(t *testing.T, seeded bool) *nomadFSM {
	broker := testBroker(t, 0)
	dispatcher, _ := testPeriodicDispatcher(t)
	fsm, err := NewFSM(&FSMConfig{
		EvalBroker: broker, Periodic: dispatcher, Blocked: NewBlockedEvals(broker, hclog.NewNullLogger()),
		Logger: hclog.NewNullLogger(), Region: "global", EnableEventBroker: true, EventBufferSize: 100,
		JobTrackedVersions: structs.JobDefaultTrackedVersions,
	})
	must.NoError(t, err)

	var (
		fill       = requestFiller{op: structs.VarOpSet}
		deployment structs.Deployment
		alloc      structs.Allocation
		job        structs.Job
		eval       structs.Evaluation
	)
	if !seeded {
		return fsm
	}
	for i, msgType := range []structs.MessageType{
		structs.QuotaSpecUpsertRequestType, structs.NamespaceUpsertRequestType, structs.NodePoolUpsertRequestType,
		structs.NodeRegisterRequestType, structs.CSIVolumeRegisterRequestType,
		structs.ObjectKindUpsertRequestType, structs.CustomObjectUpsertRequestType,
		structs.SecretEngineApplyRequestType, structs.SecretLeaseApplyRequestType, structs.ACLPolicyUpsertRequestType,
		structs.ServiceRegistrationUpsertRequestType,
	} {
		req := reflect.New(reflect.TypeOf(logRequests[msgType]))
		fill.fill(req.Elem())
		buf, err := structs.Encode(msgType, req.Interface())
		must.NoError(t, err)
		resp := fsm.Apply(&raft.Log{Index: uint64(2 + i), Data: buf})
		must.Nil(t, resp, must.Sprintf("%T", req.Interface()))
	}
	fill.fill(reflect.ValueOf(&job).Elem())
	must.NoError(t, fsm.State().UpsertJob(structs.MsgTypeTestSetup, 18, nil, &job))
	fill.fill(reflect.ValueOf(&eval).Elem())
	must.NoError(t, fsm.State().UpsertEvals(structs.MsgTypeTestSetup, 19, []*structs.Evaluation{&eval}))
	fill.fill(reflect.ValueOf(&deployment).Elem())
	deployment.Status = structs.DeploymentStatusRunning
	for _, group := range deployment.TaskGroups {
		group.ProgressDeadline = time.Minute
	}
	must.NoError(t, fsm.State().UpsertDeployment(20, &deployment))
	fill.fill(reflect.ValueOf(&alloc).Elem())
	must.NoError(t, fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, 21, []*structs.Allocation{&alloc}))
	return fsm
}

// A request that a server wrote to the log is applied by every server, and again
// at each start: none may end the process, whatever it lacks. The test empties
// each pointer, list and map of each request, one at a time. An empty entry of a
// list or a map is refused.
func TestFSM_Apply_EmptyParts(t *testing.T) {
	ci.Parallel(t)

	index := uint64(100)
	apply := func(fsm *nomadFSM, msgType structs.MessageType, req any) (resp any, panicked string) {
		defer func() {
			if r := recover(); r != nil {
				for line := range strings.Lines(string(debug.Stack())) {
					if strings.Contains(line, "/src/norca/") && !strings.Contains(line, "_test.go") {
						panicked += " < " + strings.TrimPrefix(strings.Fields(line)[0], "/src/norca/norca/")
					}
				}
				panicked = fmt.Sprint(r) + panicked
			}
		}()
		index++
		buf, err := structs.Encode(msgType, req)
		must.NoError(t, err)
		return fsm.Apply(&raft.Log{Index: index, Data: buf}), ""
	}

	found := make(map[string][]string) // the requests of each problem
	for msgType := range structs.IgnoreUnknownTypeFlag {
		request, ok := logRequests[msgType]
		if !ok {
			// A new message type needs its request in logRequests
			_, panicked := apply(logRequestFSM(t, false), msgType, struct{}{})
			must.StrContains(t, panicked, "failed to apply request", must.Sprintf("message type %d", msgType))
			continue
		}
		for n := range 8 {
			fill := requestFiller{yes: n%2 == 1, number: int64(n / 2 % 2),
				op: []structs.VarOp{structs.VarOpSet, structs.VarOpDelete, structs.VarOpCAS, structs.VarOpDeleteCAS}[n%4]}
			seeded := n >= 4
			fsm := logRequestFSM(t, seeded)
			req := reflect.New(reflect.TypeOf(request))
			fill.fill(req.Elem())
			try := func(path string, entry bool) {
				what := fmt.Sprintf("%T %s", request, path)
				resp, panicked := apply(fsm, msgType, req.Interface())
				if panicked != "" {
					found[panicked] = append(found[panicked], what)
					fsm = logRequestFSM(t, seeded) // the transaction is still open
					return
				}
				err, _ := resp.(error)
				if entry && msgType != structs.AllocUpdateRequestType && (err == nil || !strings.Contains(err.Error(), path)) {
					found["not refused"] = append(found["not refused"], what)
				}
			}
			try("all there", false)
			emptied(req.Elem(), "", make(map[reflect.Type]bool), try)
			req.Elem().SetZero()
			try("nothing there", false)
		}
	}
	for problem, requests := range found {
		t.Errorf("%s\n%s", problem, strings.Join(slices.Compact(requests), "\n"))
	}
}

// raftApply refuses what the apply would: the entry does not get into the log.
func TestServer_RaftApply_EmptyEntry(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	alloc := mock.Alloc()
	must.NoError(t, s.State().UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{alloc}))

	valid := func() *structs.AllocUpdateDesiredTransitionRequest {
		return &structs.AllocUpdateDesiredTransitionRequest{
			Allocs:       map[string]*structs.DesiredTransition{alloc.ID: {Migrate: pointer.Of(true)}},
			WriteRequest: structs.WriteRequest{Region: "global"},
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*structs.AllocUpdateDesiredTransitionRequest)
		want   string
	}{
		{"transition", func(r *structs.AllocUpdateDesiredTransitionRequest) { r.Allocs[alloc.ID] = nil },
			`empty entry: Allocs["` + alloc.ID + `"]`},
		{"evaluation", func(r *structs.AllocUpdateDesiredTransitionRequest) { r.Evals = []*structs.Evaluation{nil} },
			"empty entry: Evals[0]"},
		{"status of an evaluation", func(r *structs.AllocUpdateDesiredTransitionRequest) {
			r.Evals = []*structs.Evaluation{{ID: uuid.Generate(), Namespace: "default", JobID: "web", Status: "none"}}
		}, `invalid status "none"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := valid()
			tc.change(req)
			err := s.RPC("Alloc.UpdateDesiredTransition", req, &structs.GenericResponse{})
			must.ErrorContains(t, err, tc.want)
			out, err := s.State().AllocByID(nil, alloc.ID)
			must.NoError(t, err)
			must.False(t, out.DesiredTransition.ShouldMigrate())
		})
	}
	must.NoError(t, s.RPC("Alloc.UpdateDesiredTransition", valid(), &structs.GenericResponse{}))
}

// eachLogRequestRound calls f for logs with other values in the requests, on an
// empty store and on one with the objects that they name.
func eachLogRequestRound(t *testing.T, f func(t *testing.T, seeded bool, entries []*raft.Log, names []string)) {
	for round := range 8 {
		for _, seeded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/seeded=%v", round, seeded), func(t *testing.T) {
				entries, names := logRequestEntries(t, round)
				f(t, seeded, entries, names)
			})
		}
	}
}

// logRequestEntries returns a log with an entry of each message type. What deletes
// comes last, so that the others find what they refer to.
func logRequestEntries(t *testing.T, round int) (entries []*raft.Log, names []string) {
	deletes := regexp.MustCompile("Delete|Deregister|Purge|Reap")
	var types, deleting []structs.MessageType
	for _, msgType := range slices.Sorted(maps.Keys(logRequests)) {
		if deletes.MatchString(fmt.Sprintf("%T", logRequests[msgType])) {
			deleting = append(deleting, msgType)
		} else {
			types = append(types, msgType)
		}
	}

	add := func(msgType structs.MessageType, req any) {
		buf, err := structs.Encode(msgType, req)
		must.NoError(t, err)
		entries = append(entries, &raft.Log{Index: uint64(100 + len(entries)), Data: buf})
		names = append(names, strings.TrimPrefix(fmt.Sprintf("%T", req), "*"))
	}
	for _, status := range []string{structs.DeploymentStatusPaused, structs.DeploymentStatusRunning} {
		add(structs.DeploymentStatusUpdateRequestType, structs.DeploymentStatusUpdateRequest{
			DeploymentUpdate: &structs.DeploymentStatusUpdate{DeploymentID: logRequestID, Status: status}})
	}
	add(structs.DeploymentPromoteRequestType, structs.ApplyDeploymentPromoteRequest{
		DeploymentPromoteRequest: structs.DeploymentPromoteRequest{DeploymentID: logRequestID, All: true}})
	fill := requestFiller{entries: 1 + round/4, force: true, yes: round%2 == 1, number: int64(round / 2 % 2),
		op: []structs.VarOp{structs.VarOpSet, structs.VarOpDelete, structs.VarOpCAS, structs.VarOpDeleteCAS}[round%4]}
	for _, msgType := range append(types, deleting...) {
		req := reflect.New(reflect.TypeOf(logRequests[msgType]))
		fill.fill(req.Elem())
		add(msgType, req.Interface())
	}
	return entries, names
}

// Every server applies the same log, each at its own time and again after a
// restart: the state must be the same. A clock, a random number or the order of a
// map in the apply makes the states differ.
func TestFSM_Apply_SameStateOnEachServer(t *testing.T) {
	ci.Parallel(t)

	eachLogRequestRound(t, func(t *testing.T, seeded bool, entries []*raft.Log, names []string) {
		first, second := logRequestFSM(t, seeded), logRequestFSM(t, seeded)
		var want []map[string][]any // the rows of the tables after each entry
		for _, entry := range entries {
			first.Apply(entry)
			want = append(want, state.TestAllRows(t, first.State()))
		}
		time.Sleep(1100 * time.Millisecond) // a time can be kept in seconds
		for i, entry := range entries {
			second.Apply(entry)
			got := state.TestAllRows(t, second.State())
			for table, rows := range want[i] {
				if !reflect.DeepEqual(rows, got[table]) {
					t.Fatalf("after %s the table %s differs:\n%s", names[i], table, strings.Join(pretty.Diff(rows, got[table]), "\n"))
				}
			}
		}
	})
}

// A blocking query sleeps on until the index of the table is above the one that it
// waits with: whoever changes a row has to raise it.
func TestFSM_Apply_RaisesIndexOfTables(t *testing.T) {
	ci.Parallel(t)

	// The readers of these take the index of the object, or, for variables_quota,
	// that of the variables. Nobody waits for the counts of the custom objects.
	others := []string{"index", "autopilot-config", "cluster_meta", state.TableCustomObjectCounts, "job_submission",
		"scheduler_config", "variables_quota"}
	eachLogRequestRound(t, func(t *testing.T, seeded bool, entries []*raft.Log, names []string) {
		fsm := logRequestFSM(t, seeded)
		before := state.TestAllRows(t, fsm.State())
		for i, entry := range entries {
			fsm.Apply(entry)
			after := state.TestAllRows(t, fsm.State())
			for table, rows := range after {
				if slices.Contains(others, table) || slices.Equal(before[table], rows) {
					continue
				}
				index, err := fsm.State().Index(table)
				must.NoError(t, err)
				if index != entry.Index {
					t.Errorf("%s changes the table %s and leaves its index", names[i], table)
				}
			}
			before = after
		}
	})
}

// A server that starts from its snapshot has the rows of the servers that ran on.
func TestFSM_SnapshotRestore_EachTable(t *testing.T) {
	ci.Parallel(t)

	eachLogRequestRound(t, func(t *testing.T, seeded bool, entries []*raft.Log, names []string) {
		fsm := logRequestFSM(t, seeded)
		missing := map[string]bool{}
		for i, entry := range entries {
			fsm.Apply(entry)
			restored := state.TestAllRows(t, testSnapshotRestore(t, fsm).State())
			for table, rows := range state.TestAllRows(t, fsm.State()) {
				if len(rows) != len(restored[table]) && !missing[table] {
					missing[table] = true
					t.Errorf("after %s the table %s has %d rows, and %d after a restore", names[i], table, len(rows), len(restored[table]))
				}
			}
		}
	})
}

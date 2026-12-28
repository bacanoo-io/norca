// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"reflect"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// A Copy has every field, so that one which is added later is not forgotten. It
// works for a value without any too.
func TestCopy_AllFields(t *testing.T) {
	testutil.Parallel(t)

	testCopy(t, (*CheckRestart).Copy)
	testCopy(t, (*Consul).Copy)
	testCopy(t, (*ConsulGateway).Copy)
	testCopy(t, (*ConsulGatewayProxy).Copy)
	testCopy(t, (*ConsulGatewayTLSConfig).Copy)
	testCopy(t, (*ConsulIngressConfigEntry).Copy)
	testCopy(t, (*ConsulIngressListener).Copy)
	testCopy(t, (*ConsulIngressService).Copy)
	testCopy(t, (*ConsulLinkedService).Copy)
	testCopy(t, (*ConsulMeshConfigEntry).Copy)
	testCopy(t, (*ConsulMeshGateway).Copy)
	testCopy(t, (*ConsulTerminatingConfigEntry).Copy)
	testCopy(t, (*ConsulUpstream).Copy)
	testCopy(t, (*DisruptionBudget).Copy)
	testCopy(t, (*JobSubmission).Copy)
	testCopy(t, (*MigrateStrategy).Copy)
	testCopy(t, (*ReschedulePolicy).Copy)
	testCopy(t, (*TLSConfig).Copy)
	testCopy(t, (*UpdateStrategy).Copy)
	testCopy(t, (*Variable).Copy)
	testCopy(t, (*WaitConfig).Copy)
}

func testCopy[T any](t *testing.T, copyOf func(*T) *T) {
	t.Helper()
	t.Run(reflect.TypeFor[T]().Name(), func(t *testing.T) {
		must.Eq(t, filled[T](), copyOf(filled[T]()))
		must.NotNil(t, copyOf(new(T)))
	})
}

// A Merge takes over every field that the other one sets.
func TestMerge_AllFields(t *testing.T) {
	testutil.Parallel(t)

	testMerge(t, (*MigrateStrategy).Merge)
	testMerge(t, (*ReschedulePolicy).Merge)
	testMerge(t, (*Resources).Merge, "IOPS") // no longer used
	testMerge(t, (*RestartPolicy).Merge)
	testMerge(t, (*UpdateStrategy).Merge)
	testMerge(t, (*CSIMountOptions).Merge, "ExtraKeysHCL") // only for the parser
	testMerge(t, func(into, other *CheckRestart) { *into = *into.Merge(other) })
}

func testMerge[T any](t *testing.T, merge func(into, other *T), without ...string) {
	t.Helper()
	t.Run(reflect.TypeFor[T]().Name(), func(t *testing.T) {
		want, got := filled[T](), new(T)
		merge(got, filled[T]())
		for _, field := range without {
			reflect.ValueOf(want).Elem().FieldByName(field).SetZero()
		}
		must.Eq(t, want, got)
	})
}

// The stub of an allocation has each field of the stub that the servers send,
// from the allocation and from its job.
func TestAllocation_Stub(t *testing.T) {
	testutil.Parallel(t)

	alloc := filled[Allocation]()
	stub := reflect.ValueOf(alloc.Stub()).Elem()
	for i := range stub.NumField() {
		name := stub.Type().Field(i).Name
		switch name {
		case "JobType":
			must.Eq(t, *alloc.Job.Type, stub.Field(i).String())
		case "JobVersion":
			must.Eq(t, *alloc.Job.Version, stub.Field(i).Uint())
		case "AllocatedResources":
			// The servers send it only to who asks for it.
			must.True(t, stub.Field(i).IsNil())
		default:
			must.Eq(t, reflect.ValueOf(alloc).Elem().FieldByName(name).Interface(), stub.Field(i).Interface(),
				must.Sprint(name))
		}
	}

	// A job that did not come from a server need not have them.
	must.Eq(t, &AllocationListStub{ID: "a"}, (&Allocation{ID: "a", Job: &Job{}}).Stub())
}

// The methods that read parts of a job take one in which they are missing.
func TestJob_MissingParts(t *testing.T) {
	testutil.Parallel(t)

	group := &TaskGroup{Name: pointerOf("web"), ReschedulePolicy: &ReschedulePolicy{}}
	job := &Job{TaskGroups: []*TaskGroup{nil, {}, group}}
	must.Eq(t, group, job.LookupTaskGroup("web"))
	must.Nil(t, job.LookupTaskGroup("db"))
	must.Nil(t, (*Job)(nil).LookupTaskGroup("web"))

	must.Eq(t, group, Allocation{Job: job, TaskGroup: "web"}.GetTaskGroup())
	must.Nil(t, Allocation{TaskGroup: "web"}.GetTaskGroup())
	attempted, available := Allocation{Job: job, TaskGroup: "web"}.RescheduleInfo(testTime)
	must.Zero(t, attempted)
	must.Zero(t, available)

	must.Eq(t, "0 in 0s with  delay, max_delay = 0s", (&ReschedulePolicy{}).String())
	must.Eq(t, "unlimited with constant delay, max_delay = 0s",
		(&ReschedulePolicy{Unlimited: pointerOf(true), DelayFunction: pointerOf("constant")}).String())

	// The type of the spec is cron when none is given, as Canonicalize sets it.
	next, err := (&PeriodicConfig{Spec: pointerOf("@hourly")}).Next(testTime)
	must.NoError(t, err)
	must.Eq(t, testTime.Truncate(time.Hour).Add(time.Hour), next)
	next, err = (*PeriodicConfig)(nil).Next(testTime)
	must.NoError(t, err)
	must.True(t, next.IsZero())
}

var testTime = time.Date(2026, 12, 28, 10, 30, 0, 0, time.UTC)

// The services of a listener are canonicalized with it.
func TestConsulIngressListener_Canonicalize_Services(t *testing.T) {
	testutil.Parallel(t)

	l := &ConsulIngressListener{Services: []*ConsulIngressService{{Name: "web", Hosts: []string{}}}}
	l.Canonicalize()
	must.Nil(t, l.Services[0].Hosts)
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// fillFields sets every field below v to a value that is not zero: one element in each
// slice and map, a new object behind each pointer.
func fillFields(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillFields(v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillFields(v.Field(i))
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillFields(v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		value := reflect.New(v.Type().Elem()).Elem()
		fillFields(value)
		v.SetMapIndex(reflect.ValueOf("key").Convert(v.Type().Key()), value)
	case reflect.Interface:
		v.Set(reflect.ValueOf("value"))
	case reflect.String:
		v.SetString("value")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(7)
	default:
		panic("fillFields: a field of the kind " + v.Kind().String())
	}
}

// eachChange changes one thing below v after the other, calls f with its path, and
// takes the change back: each plain value, and each pointer, slice and map as a whole.
func eachChange(v reflect.Value, path string, f func(path string)) {
	change := func(name string, to reflect.Value) {
		before := reflect.New(v.Type()).Elem()
		before.Set(v)
		v.Set(to)
		f(name)
		v.Set(before)
	}
	switch v.Kind() {
	case reflect.Pointer:
		change(path+" removed", reflect.Zero(v.Type()))
		eachChange(v.Elem(), path, f)
	case reflect.Struct:
		for i := range v.NumField() {
			if field := v.Type().Field(i); field.IsExported() {
				eachChange(v.Field(i), path+"."+field.Name, f)
			}
		}
	case reflect.Slice:
		change(path+" removed", reflect.Zero(v.Type()))
		eachChange(v.Index(0), path+"[]", f)
	case reflect.Map:
		change(path+" removed", reflect.Zero(v.Type()))
		// The values of a map cannot be changed in place
		key := v.MapKeys()[0]
		value := reflect.New(v.Type().Elem()).Elem()
		value.Set(v.MapIndex(key))
		eachChange(value, path+"[]", func(path string) {
			before := v.MapIndex(key)
			v.SetMapIndex(key, value)
			f(path)
			v.SetMapIndex(key, before)
		})
	case reflect.Interface:
		change(path, reflect.ValueOf("other"))
	case reflect.String:
		change(path, reflect.ValueOf("other").Convert(v.Type()))
	case reflect.Bool:
		change(path, reflect.ValueOf(!v.Bool()).Convert(v.Type()))
	default:
		change(path, reflect.ValueOf(8).Convert(v.Type()))
	}
}

// restarts is the reason of a field whose change does restart the tasks.
const restarts = "restarts"

// inPlaceFields are the fields of a task group whose change leaves the allocation where it
// is, with the reason: the client takes the new value over for the running task, which a
// test of the client shows, or it has no effect on a running task. A field that is not named
// here restarts the tasks. So a new field of the job has to be compared in structs.TasksUpdated, or
// to be named here. The longest name counts; one with the reason restarts is an exception
// from a shorter one.
var inPlaceFields = map[string]string{
	".Count":                 "allocations are placed or stopped",
	".EphemeralDisk.Sticky":  "for the next placement",
	".EphemeralDisk.Migrate": "for the next placement, whose client reads it from the new allocation",
	".Tasks[].Resources.Devices[].Affinities": "for the next placement",
	".Update":                        "read by the scheduler and the deployment watcher",
	".Migrate":                       "read by the drainer",
	".Disruption":                    "read by the servers before a stop",
	".ReschedulePolicy":              "read by the scheduler",
	".Scaling":                       "read by the autoscaler",
	".Metrics":                       "read by the autoscaler, and by the client from the allocation for each sample",
	".Constraints":                   "the node is checked again",
	".Affinities":                    "for the next placement",
	".Spreads":                       "for the next placement",
	".Colocate":                      "the node is checked again",
	".Separate":                      "the node is checked again",
	".MaxClientDisconnect":           "read by the servers",
	".Preemptible":                   "read by the servers",
	".StopAfterClientDisconnect":     "taken over, TestHeartbeatStop_UpdateInPlace",
	".ShutdownDelay":                 "taken over, TestGroupServiceHook_ShutdownDelayUpdate",
	".RestartPolicy":                 "taken over, TestTaskRunner_UpdateInPlace_RestartPolicy",
	".RestartPolicy.RenderTemplates": restarts,
	".RestartPolicy removed":         restarts, // here with RenderTemplates
	".Consul":                        "a job with a Consul namespace is refused",
	".Services":                      "registered again",
	".Services removed":              restarts, // here with Connect
	".Services[].Name":               restarts, // here with Connect
	".Services[].PortLabel":          restarts, // here with Connect
	".Services[].Connect":            restarts,
	".Services[].Connect.SidecarService.Tags":                                          "registered again, the proxy reads it from Consul",
	".Services[].Connect.SidecarService.Meta":                                          "registered again, the proxy reads it from Consul",
	".Services[].Connect.SidecarService.DisableDefaultTCPCheck":                        "registered again",
	".Services[].Connect.SidecarService.Proxy":                                         "registered again, the proxy reads it from Consul",
	".Services[].Connect.SidecarService.Proxy removed":                                 restarts, // here with upstreams
	".Services[].Connect.SidecarService.Proxy.Upstreams removed":                       restarts,
	".Services[].Connect.SidecarService.Proxy.Upstreams[].DestinationName":             restarts, // in the environment of the tasks
	".Services[].Connect.SidecarService.Proxy.Upstreams[].LocalBindPort":               restarts, // in the environment of the tasks
	".Services[].Connect.SidecarTask.Resources.Networks[].DNS":                         "a sidecar task has the network of its group",
	".Services[].Connect.SidecarTask.Resources.Networks[].ReservedPorts[].HostNetwork": "a sidecar task has the network of its group",
	".Services[].Connect.SidecarTask.Resources.Networks[].DynamicPorts[].HostNetwork":  "a sidecar task has the network of its group",
	".Services[].MTLS":                  restarts,
	".Services[].MTLS.Upstreams":        "the client writes the configuration of the proxy again",
	".Secrets.NamespaceDefaultProvider": "set in the job, see SecretDefaultProvider",
	".SecretAccess":                     "read by the servers at each access",

	".Tasks[].Constraints":                   "the node is checked again",
	".Tasks[].Affinities":                    "for the next placement",
	".Tasks[].Services":                      "registered again",
	".Tasks[].ScalingPolicies":               "read by the autoscaler",
	".Tasks[].SecretAccess":                  "read by the servers at each access",
	".Tasks[].ShutdownDelay":                 "taken over, TestTaskRunner_UpdateInPlace_Kill",
	".Tasks[].KillTimeout":                   "taken over, TestTaskRunner_UpdateInPlace_Kill",
	".Tasks[].KillSignal":                    "taken over, TestTaskRunner_UpdateInPlace_Kill",
	".Tasks[].KillExitDone":                  "read by the servers when the task has ended",
	".Tasks[].LogConfig.MaxFiles":            "taken over, TestTaskRunner_UpdateInPlace_LogSizes",
	".Tasks[].LogConfig.MaxFileSizeMB":       "taken over, TestTaskRunner_UpdateInPlace_LogSizes",
	".Tasks[].RestartPolicy":                 "taken over, TestTaskRunner_UpdateInPlace_RestartPolicy",
	".Tasks[].RestartPolicy.RenderTemplates": restarts,
	".Tasks[].RestartPolicy removed":         restarts, // here with RenderTemplates
	".Tasks[].DispatchPayload":               "only in parameterized jobs, whose children have one version",

	".Tasks[].Resources.DiskMB":                          "not in use, the disk is that of the group",
	".Tasks[].Resources.IOPS":                            "not in use",
	".Tasks[].Resources.Networks[].Device":               "set by the scheduler",
	".Tasks[].Resources.Networks[].CIDR":                 "set by the scheduler",
	".Tasks[].Resources.Networks[].IP":                   "set by the scheduler",
	".Networks[].Device":                                 "set by the scheduler",
	".Networks[].CIDR":                                   "set by the scheduler",
	".Networks[].IP":                                     "set by the scheduler",
	".Networks[].DynamicPorts[].Value":                   "set by the scheduler",
	".Tasks[].Resources.Networks[].DynamicPorts[].Value": "set by the scheduler",
}

// longestPrefix returns the longest key of fields that path is or lies below.
func longestPrefix(fields map[string]string, path string) string {
	found := ""
	for field := range fields {
		rest, ok := strings.CutPrefix(path, field)
		if ok && (rest == "" || strings.ContainsAny(rest[:1], ".[ ")) && len(field) > len(found) {
			found = field
		}
	}
	return found
}

func filledJob() *structs.Job {
	job := &structs.Job{ID: "job", TaskGroups: []*structs.TaskGroup{{}}}
	tg := job.TaskGroups[0]
	fillFields(reflect.ValueOf(tg).Elem())
	tg.Meta = map[string]string{"group": "value"} // the key of a task would hide it
	tg.Services[0].MTLS.Mode = structs.MTLSModeSidecar
	return job
}

// Every field of a task group, found by reflection, is either compared by structs.TasksUpdated or
// named above with the reason why its change needs no new allocation.
func TestTasksUpdated_EveryField(t *testing.T) {
	ci.Parallel(t)
	a, b := filledJob(), filledJob()
	must.False(t, structs.TasksUpdated(a, b, "value").Modified)

	used := map[string]bool{}
	eachChange(reflect.ValueOf(b.TaskGroups[0]).Elem(), "", func(path string) {
		if path == ".Name" || path == ".Tasks[].Name" || strings.HasSuffix(path, "[] removed") {
			return // another group or task, or a list with nil in it
		}
		if slices.Contains([]string{".Tasks[].Resources removed", ".Tasks[].LogConfig removed", ".EphemeralDisk removed"}, path) {
			return // they always have a value after Job.Canonicalize
		}
		destructive := structs.TasksUpdated(a, b, "value").Modified
		if back := structs.TasksUpdated(b, a, "value").Modified; back != destructive && path != ".Services[].Connect removed" {
			t.Errorf("%s: destructive %v, and %v for the change back", path, destructive, back)
		}
		field := longestPrefix(inPlaceFields, path)
		used[field] = true
		inPlace := field != "" && inPlaceFields[field] != restarts
		if !inPlace && !destructive {
			t.Errorf("%s: a change is not noticed. Compare it in structs.TasksUpdated, or name it in inPlaceFields", path)
		}
		if inPlace && destructive {
			t.Errorf("%s: a change restarts the tasks, but it is named in inPlaceFields", path)
		}
	})
	for field := range inPlaceFields {
		if !used[field] {
			t.Errorf("%s is no field of a task group", field)
		}
	}
}

// job plan marks a changed task with "forces create/destroy update" or "forces in-place
// update". It says what the scheduler does: the change of each field of a task, one at a
// time, is annotated as structs.TasksUpdated decides.
func TestAnnotate_AgreesWithTasksUpdated(t *testing.T) {
	ci.Parallel(t)
	a, b := filledJob(), filledJob()
	a.Datacenters, b.Datacenters = []string{"dc1"}, []string{"dc1"}
	var wrong []string
	eachChange(reflect.ValueOf(b.TaskGroups[0]).Elem(), "", func(path string) {
		if path == ".Name" || path == ".Tasks[].Name" || path == ".Tasks removed" || strings.HasSuffix(path, "[] removed") ||
			slices.Contains([]string{".Tasks[].RestartPolicy removed", ".Tasks[].Resources removed", ".Tasks[].LogConfig removed", ".EphemeralDisk removed"}, path) {
			return
		}
		diff, err := a.Diff(b, false)
		must.NoError(t, err)
		must.NoError(t, Annotate(diff, nil, a, b))
		does := structs.TasksUpdated(b, a, "value").Modified
		if len(diff.TaskGroups) == 0 || diff.TaskGroups[0].Type == structs.DiffTypeNone {
			if does {
				wrong = append(wrong, path+": restarts, but is not in the diff")
			}
			return
		}
		if !strings.HasPrefix(path, ".Tasks[]") || len(diff.TaskGroups[0].Tasks) == 0 {
			return // only tasks are annotated
		}
		said := slices.Contains(diff.TaskGroups[0].Tasks[0].Annotations, AnnotationForcesDestructiveUpdate)
		if said != does {
			wrong = append(wrong, fmt.Sprintf("%s: restarts %v, job plan says %v", path, does, said))
		}
	})
	must.SliceEmpty(t, wrong, must.Sprint(strings.Join(wrong, "\n")))
}

// Two main tasks of 500 MHz run at once and count 1000 MHz. A new version makes one of
// them a poststop task. Were that updated in place, the allocation counts
// max(500 main, 500 poststop) = 500 MHz, but its client would still run both at once.
func TestTasksUpdated_LifecycleKeepsResources(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 1)
	job := sr6Job(structs.JobTypeService, "web")
	tg := job.TaskGroups[0]
	second := tg.Tasks[0].Copy()
	second.Name = "second"
	tg.Tasks = append(tg.Tasks, second)
	tg.ReschedulePolicy = &structs.DefaultServiceJobReschedulePolicy
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	before := c.live(job)[c.nodes[0].ID][0]
	must.Eq(t, int64(1000), before.ComparableResources().Flattened.Cpu.CpuShares)

	next := sr6Change(job, func(j *structs.Job) {
		j.TaskGroups[0].Tasks[1].Lifecycle = &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPoststop}
	})
	must.NoError(t, next.Validate())
	c.register(next)
	c.evaluate(next, structs.EvalTriggerJobRegister, false)
	live := c.live(job)[c.nodes[0].ID]
	must.Len(t, 1, live)
	must.NotEq(t, before.ID, live[0].ID, must.Sprint("the running tasks keep their order"))
	must.Eq(t, int64(500), live[0].ComparableResources().Flattened.Cpu.CpuShares)
}

// The servers compare a job that they stored earlier with the one that is registered now, and
// an allocation keeps the job it was placed with. A job of the same content restarts nothing,
// whatever form the stored one has: written and read back, with an empty object where there
// is none now, or without the defaults.
func TestTasksUpdated_StoredJob(t *testing.T) {
	ci.Parallel(t)
	jobs := map[string]*structs.Job{
		"service": mock.Job(), "batch": mock.BatchJob(), "system": mock.SystemJob(), "lifecycle": mock.LifecycleJob(),
		"connect": mock.ConnectJob(), "every field": filledJob(),
	}
	for name, job := range jobs {
		raw := job.Copy()
		empty := job.Copy()
		for _, tg := range empty.TaskGroups {
			for _, task := range tg.Tasks {
				if task.Lifecycle == nil {
					task.Lifecycle = &structs.TaskLifecycleConfig{}
				}
			}
		}
		if name != "every field" {
			job.Canonicalize()
		}
		for form, stored := range map[string]*structs.Job{"as it is": raw, "empty lifecycle": empty, "canonicalized": job.Copy()} {
			var buf bytes.Buffer
			must.NoError(t, codec.NewEncoder(&buf, structs.MsgpackHandle).Encode(stored))
			var read structs.Job
			must.NoError(t, codec.NewDecoder(&buf, structs.MsgpackHandle).Decode(&read))
			for _, tg := range job.TaskGroups {
				for _, before := range []*structs.Job{stored, &read} {
					if c := structs.TasksUpdated(before, job, tg.Name); c.Modified {
						t.Errorf("%s, %s, %s: %s: %v and %v", name, form, tg.Name, c.Label, c.Before, c.After)
					}
				}
			}
		}
	}
}

// These fields matter only for the choice of the next node, or for the next allocation that
// takes over the disk. Nothing changes for running tasks.
func TestTasksUpdated_NoNeedlessRestart(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*structs.TaskGroup){
		"ephemeral_disk.sticky":  func(tg *structs.TaskGroup) { tg.EphemeralDisk.Sticky = !tg.EphemeralDisk.Sticky },
		"ephemeral_disk.migrate": func(tg *structs.TaskGroup) { tg.EphemeralDisk.Migrate = !tg.EphemeralDisk.Migrate },
		"device affinity":        func(tg *structs.TaskGroup) { tg.Tasks[0].Resources.Devices[0].Affinities[0].Weight++ },
	} {
		a, b := filledJob(), filledJob()
		change(b.TaskGroups[0])
		if structs.TasksUpdated(b, a, "value").Modified {
			t.Errorf("a change of %s restarts the tasks", name)
		}
	}
}

// A task that becomes the one of a Connect native service, or no longer is, is placed again.
// The servers write the kind of the task when the job is registered.
func TestTasksUpdated_ConnectNative(t *testing.T) {
	ci.Parallel(t)
	plain, native := mock.Job(), mock.Job()
	native.TaskGroups[0].Services = []*structs.Service{{Name: "api", TaskName: "web", Connect: &structs.ConsulConnect{Native: true}}}
	native.TaskGroups[0].Tasks[0].Kind = structs.NewTaskKind(structs.ConnectNativePrefix, "api")
	must.True(t, structs.TasksUpdated(native, plain, "web").Modified)
	must.True(t, structs.TasksUpdated(plain, native, "web").Modified)
	must.False(t, structs.TasksUpdated(native.Copy(), native, "web").Modified)
}

// The new sticky counts for the next placement, although the allocation got it in place:
// the replacement stays on its node, not on the one that bin packing prefers.
func TestServiceSched_StickyForNextPlacement(t *testing.T) {
	ci.Parallel(t)
	for _, sticky := range []bool{true, false} {
		c := newSR6Cluster(t, 1)
		job := sr6Job(structs.JobTypeService, "web")
		c.register(job)
		c.evaluate(job, structs.EvalTriggerJobRegister, false)
		c.report(job, structs.AllocClientStatusRunning)
		home := c.nodes[0].ID
		before := c.live(job)[home][0]

		// Another node, fuller than the first one, which bin packing prefers
		full := sr6Node(t, c.Harness, "dc1", structs.NodePoolDefault, "")
		other := sr6Job(structs.JobTypeSystem, "other")
		other.TaskGroups[0].Tasks[0].Resources.CPU = 2000
		other.Constraints = []*structs.Constraint{{LTarget: "${node.unique.id}", RTarget: full.ID, Operand: "="}}
		c.register(other)
		c.evaluate(other, structs.EvalTriggerJobRegister, false)

		next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].EphemeralDisk.Sticky = sticky })
		next.Priority++ // a change for both runs
		c.register(next)
		c.evaluate(next, structs.EvalTriggerJobRegister, false)
		must.Eq(t, before.ID, c.live(job)[home][0].ID)

		last := sr6Change(next, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"v": "2"} })
		c.register(last)
		c.evaluate(last, structs.EvalTriggerJobRegister, false)
		want := full.ID
		if sticky {
			want = home
		}
		must.MapLen(t, 1, c.live(job))
		must.MapContainsKey(t, c.live(job), want, must.Sprintf("sticky %v", sticky))
	}
}

// The new affinity of a device counts for the next placement too.
func TestServiceSched_DeviceAffinityForNextPlacement(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 0)
	nodes := map[string]*structs.Node{}
	for _, model := range []string{"small", "large"} {
		node := mock.NvidiaNode()
		node.NodeResources.Devices[0].Name = model
		must.NoError(t, node.ComputeClass())
		must.NoError(t, c.State.UpsertNode(structs.MsgTypeTestSetup, c.NextIndex(), node))
		nodes[model] = node
	}
	prefer := func(tg *structs.TaskGroup, model string) {
		tg.Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "nvidia/gpu", Count: 1, Affinities: structs.Affinities{
			{LTarget: "${device.model}", RTarget: model, Operand: "=", Weight: 100},
		}}}
	}
	job := sr6Job(structs.JobTypeService, "web")
	prefer(job.TaskGroups[0], "small")
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	must.MapContainsKey(t, c.live(job), nodes["small"].ID)
	before := c.live(job)[nodes["small"].ID][0]

	next := sr6Change(job, func(j *structs.Job) { prefer(j.TaskGroups[0], "large") })
	c.register(next)
	c.evaluate(next, structs.EvalTriggerJobRegister, false)
	after := c.live(job)[nodes["small"].ID][0]
	must.Eq(t, before.ID, after.ID)
	must.Eq(t, before.AllocatedResources, after.AllocatedResources)

	last := sr6Change(next, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"v": "2"} })
	c.register(last)
	c.evaluate(last, structs.EvalTriggerJobRegister, false)
	must.MapLen(t, 1, c.live(job))
	must.MapContainsKey(t, c.live(job), nodes["large"].ID)
}

// notShown are the fields that are left out of a diff, with the reason.
var notShown = map[string]string{
	".Update.Stagger":          "the block of the job, which its groups have a copy of",
	".Scaling.ID":              "set by the servers",
	".Scaling.Type":            "set by the servers",
	".Scaling.CreateIndex":     "set by the servers",
	".Scaling.ModifyIndex":     "set by the servers",
	".Tasks[].ScalingPolicies": "not in use, a scaling block belongs to a group",

	".Tasks[].RestartPolicy removed": "a task without one has that of its group, which is the same here",
}

// job plan shows each change of a task group: every field of it, found by reflection, is in
// the diff of two jobs.
func TestJobDiff_EveryField(t *testing.T) {
	ci.Parallel(t)
	a, b := filledJob(), filledJob()
	a.Datacenters, b.Datacenters = []string{"dc1"}, []string{"dc1"}
	eachChange(reflect.ValueOf(b.TaskGroups[0]).Elem(), "", func(path string) {
		if path == ".Name" || path == ".Tasks[].Name" || strings.HasSuffix(path, "[] removed") {
			return // another group or task, or a list with nil in it
		}
		for _, contextual := range []bool{false, true} {
			diff, err := a.Diff(b, contextual)
			must.NoError(t, err)
			if !shown(diff) && longestPrefix(notShown, path) == "" {
				t.Errorf("%s: the diff does not show it (contextual %v)", path, contextual)
			}
		}
	})
}

// shown returns whether a diff has a changed field or object of a group.
func shown(diff *structs.JobDiff) bool {
	var object func(*structs.ObjectDiff) bool
	field := func(f *structs.FieldDiff) bool { return f.Type != structs.DiffTypeNone }
	object = func(o *structs.ObjectDiff) bool {
		if len(o.Fields)+len(o.Objects) == 0 {
			return o.Type == structs.DiffTypeAdded || o.Type == structs.DiffTypeDeleted // it has no fields
		}
		return slices.ContainsFunc(o.Fields, field) || slices.ContainsFunc(o.Objects, object)
	}
	return slices.ContainsFunc(diff.TaskGroups, func(tg *structs.TaskGroupDiff) bool {
		return slices.ContainsFunc(tg.Fields, field) || slices.ContainsFunc(tg.Objects, object) ||
			slices.ContainsFunc(tg.Tasks, func(task *structs.TaskDiff) bool {
				return slices.ContainsFunc(task.Fields, field) || slices.ContainsFunc(task.Objects, object)
			})
	})
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/jobspec2"
	"github.com/bacanoo-io/norca/norca/norca/admission"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

const testVMImageDigest2 = "sha256:0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b"

// vmJobServer starts a server without schedulers that has the default source
// "company" with the image "debian-13".
func vmJobServer(t *testing.T, webhooks ...*config.AdmissionWebhookConfig) (*certTest, func()) {
	t.Helper()
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.AdmissionConfig = &config.AdmissionConfig{Webhooks: webhooks}
	})
	testutil.WaitForLeader(t, s.RPC)
	waitOperatorKinds(t, s)
	c := &certTest{t: t, s: s, token: root.SecretID}
	c.writeVMStore("company", func(spec map[string]any) { spec["default"] = true })
	return c, cleanup
}

func (c *certTest) writeVMStore(name string, change func(spec map[string]any)) {
	c.t.Helper()
	_, err := c.applyObject(vmStoreObject(name, change))
	must.NoError(c.t, err)
}

func (c *certTest) deleteVMStore(name string) {
	c.t.Helper()
	_, err := c.deleteReply(structs.VMGroup, structs.VMStoreKind, name, "", false)
	must.NoError(c.t, err)
}

// setVMImage gives the image "debian-13" of a source another digest.
func setVMImage(digest string) func(spec map[string]any) {
	return func(spec map[string]any) {
		spec["default"] = true
		spec["image"].(map[string]any)["debian-13"].(map[string]any)["checksum"] = digest
	}
}

// vmJob is the job of the design: a group "vm" with a task "vm".
func vmJob(change func(tg *structs.TaskGroup, task *structs.Task)) *structs.Job {
	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Name, tg.Count = "vm", 1
	tg.Networks = structs.Networks{{Mode: "bridge", DynamicPorts: []structs.Port{{Label: "ssh", To: 22}}}}
	tg.Constraints = nil
	tg.Services = []*structs.Service{{Name: "ci-runner", PortLabel: "ssh", Provider: structs.ServiceProviderNomad,
		Checks: []*structs.ServiceCheck{{Name: "ssh", Type: "tcp", Interval: 10 * time.Second, Timeout: 2 * time.Second}}}}
	task := &structs.Task{
		Name:      "vm",
		Driver:    "vm",
		Config:    map[string]any{"image": "debian-13", "root_size": "20GiB", "vcpus": 2, "agent": true},
		Resources: &structs.Resources{CPU: 1000, MemoryMB: 4096},
		LogConfig: structs.DefaultLogConfig(),

		KillTimeout: time.Minute,
	}
	tg.Tasks = []*structs.Task{task}
	if change != nil {
		change(tg, task)
	}
	job.Canonicalize()
	return job
}

// otherTask is a task of another driver for the group of a VM.
func otherTask(name string) *structs.Task {
	return &structs.Task{Name: name, Driver: "docker", Config: map[string]any{"image": "log:1"},
		Resources: &structs.Resources{CPU: 100, MemoryMB: 64}, LogConfig: structs.DefaultLogConfig()}
}

// callJob sends the request over the wire, so that the numbers of a config have
// the type that they have there.
func (c *certTest) callJob(method string, req, resp any) error {
	return msgpackrpc.CallWithCodec(rpcClient(c.t, c.s), "Job."+method, req, resp)
}

func (c *certTest) registerVMJob(job *structs.Job) (*structs.JobRegisterResponse, error) {
	var resp structs.JobRegisterResponse
	err := c.callJob("Register", &structs.JobRegisterRequest{Job: job, WriteRequest: c.write(job.Namespace)}, &resp)
	return &resp, err
}

func (c *certTest) validateJob(job *structs.Job) *structs.JobValidateResponse {
	c.t.Helper()
	var resp structs.JobValidateResponse
	must.NoError(c.t, c.callJob("Validate", &structs.JobValidateRequest{Job: job, WriteRequest: c.write(job.Namespace)}, &resp))
	return &resp
}

func (c *certTest) revertJob(job *structs.Job, version uint64) (*structs.JobRegisterResponse, error) {
	var resp structs.JobRegisterResponse
	err := c.callJob("Revert", &structs.JobRevertRequest{JobID: job.ID, JobVersion: version, WriteRequest: c.write(job.Namespace)}, &resp)
	return &resp, err
}

func (c *certTest) storedJob(job *structs.Job) *structs.Job {
	c.t.Helper()
	stored, err := c.s.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(c.t, err)
	must.NotNil(c.t, stored)
	return stored
}

// mustRunImage checks the image of the task in the stored job.
func (c *certTest) mustRunImage(job *structs.Job, version uint64, image, digest string) {
	c.t.Helper()
	stored := c.storedJob(job)
	must.Eq(c.t, version, stored.Version)
	config := stored.TaskGroups[0].Tasks[0].Config
	must.Eq(c.t, any(image), config["image"])
	must.Eq(c.t, any(digest), config["image_digest"])
}

// constraintsOfVM returns the constraints of a group as "<attribute> <operand>".
func constraintsOfVM(tg *structs.TaskGroup) []string {
	var out []string
	for _, c := range tg.Constraints {
		if strings.HasPrefix(c.LTarget, "${attr.driver.vm") {
			out = append(out, c.LTarget+" "+c.Operand)
		}
	}
	return out
}

// The stored version names the source, the image and the digest, and the nodes
// that can run it.
func TestJobVM_NameBecomesDigest(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	const qemu, uefi = "${attr.driver.vm.hypervisor.qemu} is_set", "${attr.driver.vm.firmware.uefi} is_set"
	job := vmJob(nil)
	resp, err := c.registerVMJob(job)
	must.NoError(t, err)
	must.Eq(t, "", resp.Warnings)
	c.mustRunImage(job, 0, "company/debian-13", testVMImageDigest)
	must.Eq(t, []string{qemu, uefi}, constraintsOfVM(c.storedJob(job).TaskGroups[0]))
	// Everything else is as it was written.
	must.Eq(t, any("20GiB"), c.storedJob(job).TaskGroups[0].Tasks[0].Config["root_size"])

	// The job file of the design, with the machine type in its block. A block
	// has another form after each way to the servers.
	parsed, err := jobspec2.Parse("ci.nomad.hcl", strings.NewReader(`
job "ci" {
  group "vm" {
    task "vm" {
      driver = "vm"
      config {
        image     = "company/debian-13"
        root_size = "20GiB"
        vcpus     = 2
        firmware  = "bios"
        user_data = "local/user-data"
        qemu {
          machine = "pc-q35-7.2"
        }
      }
    }
  }
}`))
	must.NoError(t, err)
	encoded, err := json.Marshal(parsed.TaskGroups[0].Tasks[0].Config)
	must.NoError(t, err)
	var fromJSON map[string]any
	must.NoError(t, json.Unmarshal(encoded, &fromJSON))
	for name, raw := range map[string]map[string]any{"HCL": parsed.TaskGroups[0].Tasks[0].Config, "JSON": fromJSON} {
		job := vmJob(func(tg *structs.TaskGroup, task *structs.Task) {
			tg.Networks[0].Mode = "cni/vlan20"
			task.Config = raw
		})
		_, err := c.registerVMJob(job)
		must.NoError(t, err, must.Sprint(name))
		c.mustRunImage(job, 0, "company/debian-13", testVMImageDigest)
		must.Eq(t, []string{qemu, "${attr.driver.vm.qemu.machine.pc-q35-7.2} is_set", "${attr.driver.vm.network.cni} is_set"},
			constraintsOfVM(c.storedJob(job).TaskGroups[0]), must.Sprint(name))
	}
}

// The mutators run again on a job that is registered again. Nothing changes
// then, and the job has no new version.
func TestJobVM_SecondMutateChangesNothing(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	hook := jobVMHook{srv: c.s}
	job := vmJob(func(tg *structs.TaskGroup, task *structs.Task) { tg.Networks[0].Mode = "cni/vlan20" })
	once, warnings, err := hook.Mutate(job.Copy())
	must.NoError(t, err)
	must.SliceEmpty(t, warnings)
	must.NotEq(t, job, once)
	twice, _, err := hook.Mutate(once.Copy())
	must.NoError(t, err)
	must.Eq(t, once, twice)

	// As a file, and as it is read from the servers.
	for range 2 {
		_, err := c.registerVMJob(job)
		must.NoError(t, err)
	}
	_, err = c.registerVMJob(c.storedJob(job))
	must.NoError(t, err)
	c.mustRunImage(job, 0, "company/debian-13", testVMImageDigest)

	// A job that a validator refuses is no error of a mutator, whatever is
	// wrong with it.
	for name, change := range map[string]func(*structs.TaskGroup, *structs.Task){
		"no config":    func(_ *structs.TaskGroup, task *structs.Task) { task.Config = nil },
		"no resources": func(_ *structs.TaskGroup, task *structs.Task) { task.Resources = nil },
		"no network":   func(tg *structs.TaskGroup, _ *structs.Task) { tg.Networks = nil },
		"no source":    func(_ *structs.TaskGroup, task *structs.Task) { task.Config["image"] = "other/debian-13" },
		"no image":     func(_ *structs.TaskGroup, task *structs.Task) { task.Config["image"] = "company/other" },
		"an address":   func(_ *structs.TaskGroup, task *structs.Task) { task.Config["image"] = "https://h/d.qcow2" },
	} {
		job := vmJob(nil)
		change(job.TaskGroups[0], job.TaskGroups[0].Tasks[0])
		image := job.TaskGroups[0].Tasks[0].Config["image"]
		out, _, err := hook.Mutate(job)
		must.NoError(t, err, must.Sprint(name))
		if _, named := image.(string); named && image != "debian-13" {
			must.Eq(t, image, out.TaskGroups[0].Tasks[0].Config["image"], must.Sprint(name))
			must.MapNotContainsKey(t, out.TaskGroups[0].Tasks[0].Config, "image_digest", must.Sprint(name))
		}
	}
}

// When the source has a new image, the same file is a new version, and its plan
// replaces the VMs.
func TestJobVM_NewImageIsANewVersion(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)

	node := mock.Node()
	for _, name := range []string{"driver.vm", "driver.vm.hypervisor.qemu", "driver.vm.firmware.uefi", "nomad.service_discovery"} {
		node.Attributes[name] = "true"
	}
	node.Attributes["nomad.version"] = "1.6.5"
	node.NodeResources.NodeNetworks = append(node.NodeResources.NodeNetworks, &structs.NodeNetworkResource{Mode: "bridge"})
	node.NodeResources.Networks = append(node.NodeResources.Networks, &structs.NetworkResource{Mode: "bridge"})
	must.NoError(t, node.ComputeClass())
	must.NoError(t, c.s.State().UpsertNode(structs.MsgTypeTestSetup, 2000, node))
	alloc := mock.Alloc()
	alloc.Job, alloc.JobID, alloc.TaskGroup, alloc.NodeID = c.storedJob(job), job.ID, "vm", node.ID
	alloc.Name = structs.AllocName(job.ID, "vm", 0)
	alloc.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, c.s.State().UpsertAllocs(structs.MsgTypeTestSetup, 2001, []*structs.Allocation{alloc}))

	plan := func() *structs.JobPlanResponse {
		t.Helper()
		var resp structs.JobPlanResponse
		must.NoError(t, c.callJob("Plan", &structs.JobPlanRequest{Job: job, Diff: true, WriteRequest: c.write(job.Namespace)}, &resp))
		return &resp
	}
	resp := plan()
	must.Eq(t, structs.DiffTypeNone, resp.Diff.Type)
	must.Eq(t, 1, resp.Annotations.DesiredTGUpdates["vm"].Ignore)

	c.writeVMStore("company", setVMImage(testVMImageDigest2))
	resp = plan()
	must.Eq(t, structs.DiffTypeEdited, resp.Diff.Type)
	must.Eq(t, 1, resp.Annotations.DesiredTGUpdates["vm"].DestructiveUpdate)
	c.mustRunImage(job, 0, "company/debian-13", testVMImageDigest) // a plan writes nothing

	_, err = c.registerVMJob(job)
	must.NoError(t, err)
	c.mustRunImage(job, 1, "company/debian-13", testVMImageDigest2)
}

// A revert does not resolve the name again: an old version starts its own image
// or nothing. The same holds for a version that somebody read from the servers
// and submits.
func TestJobVM_OldVersionKeepsItsDigest(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	first := c.storedJob(job)

	c.writeVMStore("company", setVMImage(testVMImageDigest2))
	_, err = c.registerVMJob(job)
	must.NoError(t, err)

	resp, err := c.revertJob(job, 0)
	must.NoError(t, err)
	c.mustRunImage(job, 2, "company/debian-13", testVMImageDigest)
	must.StrContains(t, resp.Warnings, `group "vm", task "vm": config.image: the source has another image with this name now`)

	resp, err = c.revertJob(job, 1)
	must.NoError(t, err)
	must.Eq(t, "", resp.Warnings)
	c.mustRunImage(job, 3, "company/debian-13", testVMImageDigest2)

	resp, err = c.registerVMJob(first)
	must.NoError(t, err)
	must.StrContains(t, resp.Warnings, "the source has another image")
	c.mustRunImage(job, 4, "company/debian-13", testVMImageDigest)

	// The image is not in the source any more. The file cannot be submitted
	// then, and an old version still can.
	c.writeVMStore("company", func(spec map[string]any) {
		spec["default"] = true
		images := spec["image"].(map[string]any)
		images["debian-14"] = images["debian-13"]
		delete(images, "debian-13")
	})
	_, err = c.registerVMJob(job)
	must.ErrorContains(t, err, `the source "company" has no image "debian-13"`)
	resp, err = c.revertJob(job, 1)
	must.NoError(t, err)
	must.StrContains(t, resp.Warnings, "the source has no image with this name any more")
	c.mustRunImage(job, 5, "company/debian-13", testVMImageDigest2)

	// The namespace lost its right, or the source is gone: an old version is
	// refused too, with one text for both.
	c.writeVMStore("company", func(spec map[string]any) { spec["namespaces"] = []any{"prod"} })
	_, denied := c.revertJob(job, 0)
	must.ErrorContains(t, denied, `can use no source of images with the name "company"`)
	c.deleteVMStore("company")
	_, err = c.revertJob(job, 0)
	must.EqError(t, err, denied.Error())
	c.mustRunImage(job, 5, "company/debian-13", testVMImageDigest2)
}

// What the servers make out of a stored job has its digest: they do not ask the
// source again.
func TestJobVM_ChildrenAndScalingKeepTheDigest(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	batch := func() *structs.Job {
		job := vmJob(nil)
		job.Type = structs.JobTypeBatch
		job.TaskGroups[0].Update, job.TaskGroups[0].Migrate = nil, nil
		return job
	}
	parameterized, periodic, scaled := batch(), batch(), vmJob(nil)
	parameterized.ParameterizedJob = &structs.ParameterizedJobConfig{}
	periodic.Periodic = &structs.PeriodicConfig{Enabled: true, SpecType: structs.PeriodicSpecCron, Spec: "0 0 1 1 *"}
	for _, job := range []*structs.Job{parameterized, periodic, scaled} {
		_, err := c.registerVMJob(job)
		must.NoError(t, err)
	}
	c.deleteVMStore("company")

	var dispatched structs.JobDispatchResponse
	must.NoError(t, c.s.RPC("Job.Dispatch", &structs.JobDispatchRequest{JobID: parameterized.ID, WriteRequest: c.write("default")}, &dispatched))
	child := parameterized.Copy()
	child.ID = dispatched.DispatchedJobID
	c.mustRunImage(child, 0, "company/debian-13", testVMImageDigest)

	derived, err := c.s.periodicDispatcher.deriveJob(c.storedJob(periodic), time.Now())
	must.NoError(t, err)
	must.Eq(t, any(testVMImageDigest), derived.TaskGroups[0].Tasks[0].Config["image_digest"])

	var resp structs.JobRegisterResponse
	must.NoError(t, c.s.RPC("Job.Scale", &structs.JobScaleRequest{JobID: scaled.ID, Count: pointer.Of(int64(3)),
		Target: map[string]string{structs.ScalingTargetGroup: "vm"}, WriteRequest: c.write("default")}, &resp))
	must.Eq(t, 3, c.storedJob(scaled).TaskGroups[0].Count)
	c.mustRunImage(scaled, 0, "company/debian-13", testVMImageDigest)
}

func TestJobVM_GivenDigestMustBeThatOfTheSource(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	withDigest := func(image, digest string) *structs.Job {
		return vmJob(func(_ *structs.TaskGroup, task *structs.Task) {
			task.Config["image"], task.Config["image_digest"] = image, digest
		})
	}
	same := withDigest("debian-13", testVMImageDigest)
	_, err := c.registerVMJob(same)
	must.NoError(t, err)
	c.mustRunImage(same, 0, "company/debian-13", testVMImageDigest)

	const refusal = "config.image_digest is not the digest that the source has for this image: leave it out"
	_, err = c.registerVMJob(withDigest("debian-13", testVMImageDigest2))
	must.ErrorContains(t, err, refusal)

	// Another job ran it, or this job under the name of another image: that
	// counts for nothing.
	c.writeVMStore("company", func(spec map[string]any) {
		setVMImage(testVMImageDigest2)(spec)
		spec["image"].(map[string]any)["debian-14"] = map[string]any{"url": "https://h/14", "checksum": testVMImageDigest2}
	})
	_, err = c.registerVMJob(withDigest("company/debian-13", testVMImageDigest))
	must.ErrorContains(t, err, refusal)
	other := withDigest("company/debian-14", testVMImageDigest)
	other.ID = same.ID
	_, err = c.registerVMJob(other)
	must.ErrorContains(t, err, refusal)
	// A digest that no version of this job had, and one that a version with
	// another driver had.
	never := withDigest("company/debian-13", "sha256:"+strings.Repeat("0c", 32))
	never.ID = same.ID
	_, err = c.registerVMJob(never)
	must.ErrorContains(t, err, refusal)
	container := vmJob(func(tg *structs.TaskGroup, _ *structs.Task) {
		tg.Tasks = []*structs.Task{otherTask("vm")}
		tg.Tasks[0].Config = map[string]any{"image": "company/debian-13", "image_digest": testVMImageDigest}
	})
	_, err = c.registerVMJob(container)
	must.NoError(t, err)
	after := withDigest("company/debian-13", testVMImageDigest)
	after.ID = container.ID
	_, err = c.registerVMJob(after)
	must.ErrorContains(t, err, refusal)
	// A job whose ID only begins like the one that ran it.
	prefix := withDigest("company/debian-13", testVMImageDigest)
	prefix.ID = same.ID[:len(same.ID)-1]
	_, err = c.registerVMJob(prefix)
	must.ErrorContains(t, err, refusal)
}

// A source that the namespace cannot use and one that is not there give the
// same text. An administrator who submits the job has no other rules.
func TestJobVM_NamespaceOfTheSource(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	c.writeVMStore("closed", func(spec map[string]any) { spec["namespaces"] = []any{"prod"} })
	c.writeVMStore("open", func(spec map[string]any) { spec["namespaces"] = []any{"prod", "default"} })

	team := c.as(mock.CreatePolicyAndToken(t, c.s.State(), 1001, "team", `namespace "default" { policy = "write" }`))
	submit := func(as *certTest, image string) error {
		_, err := as.registerVMJob(vmJob(func(_ *structs.TaskGroup, task *structs.Task) { task.Config["image"] = image }))
		return err
	}
	for _, as := range []*certTest{c, team} {
		must.NoError(t, submit(as, "open/debian-13"))
		for _, image := range []string{"debian-13", "other"} {
			closed, missing := submit(as, "closed/"+image), submit(as, "absent/"+image)
			must.ErrorContains(t, closed, `group "vm", task "vm": config.image: the namespace "default" can use no source of images with the name "closed"`)
			must.Eq(t, strings.ReplaceAll(closed.Error(), "closed", "absent"), missing.Error())
			code, _, ok := structs.CodeFromRPCCodedErr(closed)
			must.True(t, ok)
			must.Eq(t, http.StatusBadRequest, code)
		}
	}

	// The same without a default source and with one that is closed.
	c.writeVMStore("company", func(spec map[string]any) { spec["default"], spec["namespaces"] = true, []any{"prod"} })
	closed := submit(team, "debian-13")
	must.ErrorContains(t, closed, `the namespace "default" has no default source of images`)
	c.deleteVMStore("company")
	must.EqError(t, submit(team, "debian-13"), closed.Error())

	// Two default sources can only be there if something went around the object
	// API. Then the job has to name one.
	c.writeVMStore("first", func(spec map[string]any) { spec["default"] = true })
	must.NoError(t, submit(team, "debian-13"))
	second := vmStoreObject("second", func(spec map[string]any) { spec["default"] = true })
	second.ID, second.Generation = uuid.Generate(), 1
	must.NoError(t, c.s.State().UpsertCustomObject(structs.MsgTypeTestSetup, 5000, second, 0))
	must.ErrorContains(t, submit(team, "debian-13"),
		`group "vm", task "vm": config.image: the namespace "default" has more than one default source of images: name the source`)
	must.NoError(t, submit(team, "second/debian-13"))
}

func TestJobVM_Refuses(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	set := func(key string, value any) func(*structs.TaskGroup, *structs.Task) {
		return func(_ *structs.TaskGroup, task *structs.Task) { task.Config[key] = value }
	}
	service := func(tg *structs.TaskGroup) *structs.Service { return tg.Services[0] }
	script := &structs.ServiceCheck{Name: "disk", Type: "script", Command: "/bin/s3cret", Interval: 10 * time.Second, Timeout: 2 * time.Second}
	tests := []struct {
		name   string
		change func(tg *structs.TaskGroup, task *structs.Task)
		field  string
	}{
		{"address as the image", set("image", "https://u:s3cret@h/d.qcow2"), "config.image: invalid name of an image"},
		{"variable as the image", set("image", "${meta.s3cret}"), "config.image: invalid name of an image"},
		{"path as the image", set("image", "/var/lib/s3cret"), "config.image: invalid name of an image"},
		{"image that is not there", set("image", "ubuntu"), `config.image: the source "company" has no image "ubuntu"`},
		{"no vcpus with cpu", set("vcpus", nil), "config.vcpus is required with resources.cpu"},
		{"vcpus is not cores", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Resources.CPU, task.Resources.Cores = 0, 4
		}, "config.vcpus must be the number of resources.cores, or be left out"},
		{"vcpus that would take all memory of the client", set("vcpus", math.MaxInt32), "config.vcpus must be a whole number from 1 to 1024"},
		{"too many cores", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Resources.CPU, task.Resources.Cores = 0, 1025
			delete(task.Config, "vcpus")
		}, "resources.cores can be at most 1024 with a VM"},
		{"memory_max", func(_ *structs.TaskGroup, task *structs.Task) { task.Resources.MemoryMaxMB = 8192 }, "resources.memory_max"},
		{"memory", func(_ *structs.TaskGroup, task *structs.Task) { task.Resources.MemoryMB = 255 }, "resources.memory must be at least 256"},
		{"memory for a large disk", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Resources.MemoryMB, task.Config["root_size"] = 256, "1TiB"
		}, "resources.memory: a VM with these disks needs at least 260 MiB"},
		{"volume_mount", func(tg *structs.TaskGroup, task *structs.Task) {
			tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: "host", Source: "data", ReadOnly: true}}
			task.VolumeMounts = []*structs.VolumeMount{{Volume: "data", Destination: "/data", ReadOnly: true}}
		}, "volume_mount"},
		{"template with a signal", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Templates = []*structs.Template{
				{EmbeddedTmpl: "a", DestPath: "local/a", ChangeMode: "noop"},
				{EmbeddedTmpl: "s3cret", DestPath: "local/b", ChangeMode: "signal", ChangeSignal: "SIGHUP"},
			}
		}, `template 2: change_mode must be "restart" or "noop"`},
		{"template with a script", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Templates = []*structs.Template{{EmbeddedTmpl: "a", DestPath: "local/a", ChangeMode: "script",
				ChangeScript: &structs.ChangeScript{Command: "/bin/s3cret"}}}
		}, `template 1: change_mode must be "restart" or "noop"`},
		{"secret with a signal", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Secrets = []*structs.TaskSecret{{Name: "db", Path: "db", ChangeMode: "signal", ChangeSignal: "SIGHUP", Env: map[string]string{"A": "a"}}}
		}, `secret "db": change_mode must be "restart" or "noop"`},
		{"vault with a signal", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Vault = &structs.Vault{Policies: []string{"p"}, ChangeMode: "signal", ChangeSignal: "SIGHUP"}
		}, `vault: change_mode must be "restart" or "noop"`},
		{"identity in the environment", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Identity = &structs.WorkloadIdentity{Env: true}
		}, "identity"},
		{"identity as a file", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Identity = &structs.WorkloadIdentity{File: true}
		}, "identity"},
		{"script check of the task", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Services = []*structs.Service{{Name: "s", Provider: "nomad", PortLabel: "ssh", Checks: []*structs.ServiceCheck{script.Copy()}}}
		}, `check "disk" of the service "s": the type "script"`},
		{"script check of the group", func(tg *structs.TaskGroup, _ *structs.Task) {
			check := script.Copy()
			check.TaskName = "vm"
			service(tg).Checks = append(service(tg).Checks, check)
		}, `check "disk" of the service "ci-runner": the type "script"`},
		{"script check by the task of the service", func(tg *structs.TaskGroup, _ *structs.Task) {
			service(tg).TaskName, service(tg).Checks = "vm", []*structs.ServiceCheck{script.Copy()}
		}, `check "disk" of the service "ci-runner": the type "script"`},
		{"address of the driver for a service", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Services = []*structs.Service{{Name: "s", Provider: "nomad", PortLabel: "ssh", AddressMode: "driver"}}
		}, `service "s": address_mode = "driver" is not possible with a VM`},
		{"address of the driver for a check", func(tg *structs.TaskGroup, task *structs.Task) {
			tg.Services = nil
			task.Services = []*structs.Service{{Name: "s", Provider: "consul", PortLabel: "ssh", Checks: []*structs.ServiceCheck{
				{Name: "ssh", Type: "tcp", AddressMode: "driver", PortLabel: "22", Interval: 10 * time.Second, Timeout: 2 * time.Second}}}}
		}, `check "ssh" of the service "s": address_mode = "driver" is not possible with a VM`},
		{"address of the driver for a check of the group", func(tg *structs.TaskGroup, _ *structs.Task) {
			service(tg).Provider, service(tg).Checks[0].AddressMode = "consul", "driver"
		}, `check "ssh" of the service "ci-runner": address_mode = "driver" is not possible with a VM`},
		{"stop_after_client_disconnect", func(tg *structs.TaskGroup, _ *structs.Task) {
			tg.StopAfterClientDisconnect = pointer.Of(time.Minute)
		}, "stop_after_client_disconnect"},
		{"kill_signal", func(_ *structs.TaskGroup, task *structs.Task) { task.KillSignal = "SIGTERM" }, "kill_signal is not possible"},
		{"kill_exit_done", func(tg *structs.TaskGroup, task *structs.Task) {
			task.KillExitDone, tg.Update, tg.Migrate = true, nil, nil
		}, "kill_exit_done is not possible"},
		{"file beside the directories of the guest", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Templates = []*structs.Template{
				{EmbeddedTmpl: "a", DestPath: "local/a", ChangeMode: "noop"},
				{EmbeddedTmpl: "a", DestPath: "etc/s3cret", ChangeMode: "noop"},
			}
		}, `template 2: destination must be below "local/" or "secrets/"`},
		{"artifact for the shared directory", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Artifacts = []*structs.TaskArtifact{{GetterSource: "https://h/s3cret", RelativeDest: "${NORCA_ALLOC_DIR}/s3cret"}}
		}, `artifact 1: destination must be below "local/" or "secrets/"`},
		{"owner of a file", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Templates = []*structs.Template{{EmbeddedTmpl: "a", DestPath: "local/a", ChangeMode: "noop", Uid: pointer.Of(1000)}}
		}, "template 1: uid and gid are not possible"},
		{"group of a file", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Templates = []*structs.Template{{EmbeddedTmpl: "a", DestPath: "local/a", ChangeMode: "noop", Gid: pointer.Of(1000)}}
		}, "template 1: uid and gid are not possible"},
		{"volume that nothing can mount", func(tg *structs.TaskGroup, _ *structs.Task) {
			tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: "host", Source: "data", ReadOnly: true}}
		}, "volume is not possible"},
		{"sticky disk", func(tg *structs.TaskGroup, _ *structs.Task) {
			tg.EphemeralDisk = &structs.EphemeralDisk{SizeMB: 300, Sticky: true}
		}, "ephemeral_disk.sticky and migrate are not possible"},
		{"disk that moves", func(tg *structs.TaskGroup, _ *structs.Task) {
			tg.EphemeralDisk = &structs.EphemeralDisk{SizeMB: 300, Migrate: true}
		}, "ephemeral_disk.sticky and migrate are not possible"},
		{"user", func(_ *structs.TaskGroup, task *structs.Task) { task.User = "s3cret" }, "user is not possible"},
		{"device", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Resources.Devices = structs.ResourceDevices{{Name: "nvidia/gpu", Count: 1}}
		}, "resources.device"},
		{"network of the task", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Resources.Networks = structs.Networks{{DynamicPorts: []structs.Port{{Label: "x"}}}}
		}, "resources.network"},
		{"csi_plugin", func(_ *structs.TaskGroup, task *structs.Task) {
			task.CSIPluginConfig = &structs.TaskCSIPluginConfig{ID: "p", Type: structs.CSIPluginTypeNode, MountDir: "/csi"}
		}, "csi_plugin"},
		{"two VMs", func(tg *structs.TaskGroup, task *structs.Task) {
			second := task.Copy()
			second.Name = "second"
			tg.Tasks = append(tg.Tasks, second)
		}, `the group has the VMs "vm" and "second"`},
		{"network mode host", func(tg *structs.TaskGroup, _ *structs.Task) { tg.Networks[0].Mode = "host" }, "network.mode"},
		{"network mode none", func(tg *structs.TaskGroup, _ *structs.Task) { tg.Networks[0].Mode = "none" }, "network.mode"},
		{"network mode cni without a name", func(tg *structs.TaskGroup, _ *structs.Task) { tg.Networks[0].Mode = "cni/" }, "network.mode"},
		{"no network", func(tg *structs.TaskGroup, _ *structs.Task) { tg.Networks, tg.Services = nil, nil }, "network.mode"},
		{"host name", func(tg *structs.TaskGroup, _ *structs.Task) { tg.Networks[0].Hostname = "s3cret" }, "network.hostname"},
		{"connect", func(tg *structs.TaskGroup, _ *structs.Task) {
			service(tg).Provider, service(tg).PortLabel, service(tg).Checks = "consul", "22", nil
			service(tg).Connect = &structs.ConsulConnect{SidecarService: &structs.ConsulSidecarService{}}
		}, `service "ci-runner": connect`},
		{"mtls", func(tg *structs.TaskGroup, _ *structs.Task) {
			service(tg).MTLS = &structs.ServiceMTLS{Mode: structs.MTLSModeApp}
		}, `service "ci-runner": mtls`},
		{"mtls of a task", func(_ *structs.TaskGroup, task *structs.Task) {
			task.Services = []*structs.Service{{Name: "s", Provider: "nomad", PortLabel: "ssh", MTLS: &structs.ServiceMTLS{Mode: structs.MTLSModeApp}}}
		}, `service "s": mtls`},
		{"hypervisor", set("hypervisor", "s3cret"), `config.hypervisor must be "qemu"`},
		{"machine type without a number", set("qemu", []map[string]any{{"machine": "q35"}}), "config.qemu.machine must have a number"},
		{"arguments of QEMU", set("qemu", []map[string]any{{"args": "-drive s3cret"}}), `config.qemu: the key "args" is unknown`},
		{"unknown key", set("volumes", []any{"/etc/s3cret:/x"}), `config: the key "volumes" is unknown`},
		{"user data in the job", set("user_data", "#cloud-config\npassword: s3cret"), "config.user_data must be the path"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := vmJob(tc.change)
			if job.TaskGroups[0].Tasks[0].KillExitDone {
				job.Type, job.TaskGroups[0].Migrate = structs.JobTypeBatch, nil
			}
			resp := c.validateJob(job)
			ours := slices.DeleteFunc(slices.Clone(resp.ValidationErrors), func(text string) bool {
				return !strings.HasPrefix(text, `group "vm", task "vm": `)
			})
			must.Len(t, 1, ours, must.Sprintf("errors: %q", resp.ValidationErrors))
			must.StrContains(t, ours[0], tc.field)
			must.StrNotContains(t, resp.Error+resp.Warnings, "s3cret")

			_, err := c.registerVMJob(job)
			must.ErrorContains(t, err, tc.field)
			code, _, _ := structs.CodeFromRPCCodedErr(err)
			must.Eq(t, http.StatusBadRequest, code, must.Sprint(err))
			must.StrNotContains(t, err.Error(), "s3cret")
		})
	}

	// All faults of all groups at once.
	job := vmJob(func(tg *structs.TaskGroup, task *structs.Task) {
		tg.Networks[0].Mode = "host"
		task.User = "x"
		delete(task.Config, "root_size")
	})
	second := job.TaskGroups[0].Copy()
	second.Name, second.Services = "other", nil
	second.Tasks[0].Config["image"] = "absent/debian-13"
	job.TaskGroups = append(job.TaskGroups, second)
	text := c.validateJob(job).Error
	for _, group := range []string{"vm", "other"} {
		for _, field := range []string{"network.mode", "user is not possible", "config.root_size is required"} {
			must.StrContains(t, text, fmt.Sprintf("group %q, task %q: %s", group, "vm", field))
		}
	}
	must.StrContains(t, text, `group "other", task "vm": config.image: the namespace`)
}

func TestJobVM_Warns(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	const noSign, noPort = "nothing says if the guest works", "all ports of the group go to the VM"
	const shortKill = `kill_timeout is under a minute. When it is over, the VM is turned off, also if the guest is still shutting down. ` +
		`Set for example kill_timeout = "2m", and max_kill_timeout in the config of the clients to at least the same: ` +
		`its default is 30s, and a longer kill_timeout is cut to it`
	noAgent := func(_ *structs.TaskGroup, task *structs.Task) { delete(task.Config, "agent") }
	tests := []struct {
		name   string
		change func(tg *structs.TaskGroup, task *structs.Task)
		want   string
	}{
		{"agent and check", nil, ""},
		{"check only", noAgent, ""},
		{"agent only", func(tg *structs.TaskGroup, _ *structs.Task) { tg.Services[0].Checks = nil }, ""},
		{"no agent and no check", func(tg *structs.TaskGroup, task *structs.Task) {
			noAgent(tg, task)
			tg.Services[0].Checks = nil
		}, noSign},
		{"kill_timeout under a minute", func(_ *structs.TaskGroup, task *structs.Task) { task.KillTimeout = time.Minute - 1 }, shortKill},
		{"no kill_timeout", func(_ *structs.TaskGroup, task *structs.Task) { task.KillTimeout = 0 }, shortKill},
		{"another task", func(tg *structs.TaskGroup, _ *structs.Task) { tg.Tasks = append(tg.Tasks, otherTask("logs")) }, ""},
		{"another task with a service", func(tg *structs.TaskGroup, _ *structs.Task) {
			other := otherTask("logs")
			other.Services = []*structs.Service{{Name: "logs", Provider: "nomad", PortLabel: "ssh"}}
			tg.Tasks = append(tg.Tasks, other)
		}, noPort},
		{"another task with ports of its driver", func(tg *structs.TaskGroup, _ *structs.Task) {
			other := otherTask("logs")
			other.Config["ports"] = []any{"ssh"}
			tg.Tasks = append(tg.Tasks, other)
		}, noPort},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := c.validateJob(vmJob(tc.change))
			must.Eq(t, "", resp.Error)
			if tc.want == "" {
				must.Eq(t, "", resp.Warnings)
				return
			}
			must.StrContains(t, resp.Warnings, `group "vm", task "vm": `)
			must.StrContains(t, resp.Warnings, tc.want)
		})
	}

	// A batch job has no deployment that waits for the guest.
	job := vmJob(func(tg *structs.TaskGroup, task *structs.Task) {
		noAgent(tg, task)
		tg.Services[0].Checks, tg.Update, tg.Migrate = nil, nil, nil
	})
	job.Type = structs.JobTypeBatch
	job.TaskGroups[0].Migrate = nil
	must.Eq(t, "", c.validateJob(job).Warnings)
}

// What VMs can run with that looks like a refused thing.
func TestJobVM_Allows(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	for name, change := range map[string]func(tg *structs.TaskGroup, task *structs.Task){
		"cores": func(_ *structs.TaskGroup, task *structs.Task) { task.Resources.CPU, task.Resources.Cores = 0, 2 },
		"cores without vcpus": func(_ *structs.TaskGroup, task *structs.Task) {
			task.Resources.CPU, task.Resources.Cores = 0, 2
			delete(task.Config, "vcpus")
		},
		"smallest memory":       func(_ *structs.TaskGroup, task *structs.Task) { task.Resources.MemoryMB = 256 },
		"identity for a secret": func(_ *structs.TaskGroup, task *structs.Task) { task.Identity = &structs.WorkloadIdentity{} },
		"stop_after_client_disconnect of 0": func(tg *structs.TaskGroup, _ *structs.Task) {
			tg.StopAfterClientDisconnect = pointer.Of(time.Duration(0))
		},
		"service of the task": func(tg *structs.TaskGroup, task *structs.Task) {
			task.Services, tg.Services = tg.Services, nil
		},
		"files": func(_ *structs.TaskGroup, task *structs.Task) {
			task.Templates = []*structs.Template{{EmbeddedTmpl: "a", DestPath: "local/user-data", ChangeMode: "restart"}}
			task.Config["user_data"] = "local/user-data"
		},
		"variables from a file": func(_ *structs.TaskGroup, task *structs.Task) {
			task.Templates = []*structs.Template{{EmbeddedTmpl: "A=a", DestPath: "env", Envvars: true, ChangeMode: "noop"}}
		},
		"what another task has": func(tg *structs.TaskGroup, vm *structs.Task) {
			other := otherTask("logs")
			other.User = "nobody"
			other.KillSignal = "SIGHUP"
			tg.EphemeralDisk = &structs.EphemeralDisk{SizeMB: 300, Sticky: true, Migrate: true}
			vm.Templates = []*structs.Template{{EmbeddedTmpl: "a", DestPath: "${NORCA_ALLOC_DIR}/b", ChangeMode: "noop"}}
			other.Resources.MemoryMaxMB = 128
			other.Resources.MemoryMB = 64
			tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: "host", Source: "data", ReadOnly: true}}
			other.VolumeMounts = []*structs.VolumeMount{{Volume: "data", Destination: "/data", ReadOnly: true}}
			other.Templates = []*structs.Template{{EmbeddedTmpl: "a", DestPath: "local/a", ChangeMode: "signal", ChangeSignal: "SIGHUP"}}
			tg.Tasks = append(tg.Tasks, other)
			tg.Services[0].Provider = "consul" // the built-in one has no script checks
			tg.Services[0].Checks = append(tg.Services[0].Checks, &structs.ServiceCheck{Name: "s", Type: "script", Command: "x",
				TaskName: "logs", Interval: 10 * time.Second, Timeout: 2 * time.Second})
			other.Services = []*structs.Service{{Name: "s", Provider: "consul", PortLabel: "8080", AddressMode: "driver", Checks: []*structs.ServiceCheck{
				{Name: "c", Type: "tcp", AddressMode: "driver", Interval: 10 * time.Second, Timeout: 2 * time.Second}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			must.Eq(t, "", c.validateJob(vmJob(change)).Error)
		})
	}
}

// The guest gets the files below two directories of the task.
func TestReachesGuest(t *testing.T) {
	ci.Parallel(t)
	const always, never, forOthers = "always", "never", "for others"
	for destination, want := range map[string]string{
		"local":                      always,
		"local/":                     always,
		"local/a/b":                  always,
		"/local/a":                   always,
		"./secrets/a":                always,
		"etc/../secrets/a":           always,
		"${NORCA_TASK_DIR}/a":        always,
		"${NORCA_SECRETS_DIR}/a":     always,
		".":                          always, // an archive can have both directories
		"${meta.directory}/a":        always, // only the node knows it
		"${NORCA_META_directory}/a":  always,
		"etc/a":                      never,
		"/etc/a":                     never,
		"a":                          never,
		"localhost/a":                never,
		"local/../etc/a":             never,
		"${NORCA_TASK_DIR}/../etc/a": never,
		"etc/${meta.name}":           never,
		"alloc/a":                    never,
		"../alloc/a":                 forOthers,
		"${NORCA_ALLOC_DIR}/a":       forOthers,
	} {
		must.Eq(t, want != never, reachesGuest(destination, true), must.Sprint(destination))
		must.Eq(t, want == always, reachesGuest(destination, false), must.Sprint(destination))
	}
}

// The image, and all else that a VM cannot have, belongs to the other drivers.
func TestJobVM_OtherDriversUntouched(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	job := mock.Job()
	task := job.TaskGroups[0].Tasks[0]
	task.Driver = "docker"
	task.Config = map[string]any{"image": "debian-13", "image_digest": "x", "vcpus": "y", "args": []any{"a"}}
	before := job.Copy()
	hook := jobVMHook{srv: c.s}
	out, warnings, err := hook.Mutate(job)
	must.NoError(t, err)
	must.SliceEmpty(t, warnings)
	must.Eq(t, before, out)
	warnings, err = hook.Validate(job)
	must.NoError(t, err)
	must.SliceEmpty(t, warnings)

	_, err = c.registerVMJob(job)
	must.NoError(t, err)
	must.Eq(t, before.TaskGroups[0].Tasks[0].Config, c.storedJob(job).TaskGroups[0].Tasks[0].Config)

	// Beside a VM too, also with a config that would be a right one for a VM.
	mixed := vmJob(func(tg *structs.TaskGroup, _ *structs.Task) {
		tg.Tasks = append(tg.Tasks, otherTask("logs"))
		tg.Tasks[1].Config = map[string]any{"image": "debian-13", "root_size": "20GiB"}
	})
	_, err = c.registerVMJob(mixed)
	must.NoError(t, err)
	must.Eq(t, map[string]any{"image": "debian-13", "root_size": "20GiB"}, c.storedJob(mixed).TaskGroups[0].Tasks[1].Config)

	// Without a VM not even the state is read: there is none here.
	_, _, err = jobVMHook{}.Mutate(job)
	must.NoError(t, err)
	_, err = jobVMHook{}.Validate(job)
	must.NoError(t, err)
}

// What the servers added for an earlier config of the job goes with it, or a job
// that somebody read, changed and submitted would find no node. What its author
// wrote stays.
func TestJobVM_ConstraintsFollowTheConfig(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	const qemu, uefi = "${attr.driver.vm.hypervisor.qemu} is_set", "${attr.driver.vm.firmware.uefi} is_set"
	const old, now = "${attr.driver.vm.qemu.machine.pc-q35-7.2} is_set", "${attr.driver.vm.qemu.machine.pc-q35-8.2} is_set"
	const cni = "${attr.driver.vm.network.cni} is_set"
	own := []*structs.Constraint{
		{LTarget: "${attr.driver.vm.firmware.uefi}", RTarget: "true", Operand: "="},
		{LTarget: "${attr.driver.vm.qemu.machine.pc-q35-6.2}", Operand: structs.ConstraintAttributeIsSet},
		{LTarget: "${attr.driver.vm.qemu.machine.pc-q35-7.2}", Operand: structs.ConstraintAttributeIsNotSet},
		{LTarget: "${attr.driver.docker}", Operand: structs.ConstraintAttributeIsSet},
	}
	ownNames := []string{"${attr.driver.vm.firmware.uefi} =", "${attr.driver.vm.qemu.machine.pc-q35-6.2} is_set",
		"${attr.driver.vm.qemu.machine.pc-q35-7.2} is_not_set"}
	job := vmJob(func(tg *structs.TaskGroup, task *structs.Task) {
		tg.Constraints = own
		tg.Networks[0].Mode = "cni/vlan20"
		task.Config["qemu"] = map[string]any{"machine": "pc-q35-7.2"}
	})
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	must.Eq(t, append(slices.Clone(ownNames), qemu, uefi, old, cni), constraintsOfVM(c.storedJob(job).TaskGroups[0]))

	change := func(job *structs.Job) *structs.Job {
		job = job.Copy()
		job.TaskGroups[0].Networks[0].Mode = "bridge"
		config := job.TaskGroups[0].Tasks[0].Config
		config["qemu"], config["firmware"] = map[string]any{"machine": "pc-q35-8.2"}, "bios"
		return job
	}
	// Another job shows nothing about the constraints of this one.
	copied := change(c.storedJob(job))
	copied.ID = "copied"
	_, err = c.registerVMJob(copied)
	must.NoError(t, err)
	must.Eq(t, append(slices.Clone(ownNames), qemu, uefi, old, cni, now), constraintsOfVM(c.storedJob(copied).TaskGroups[0]))

	changed := change(c.storedJob(job))
	for i := range 2 {
		resp, err := c.registerVMJob(changed)
		must.NoError(t, err)
		// Each one that goes is said once.
		for _, attribute := range []string{"firmware.uefi", "qemu.machine.pc-q35-7.2", "network.cni"} {
			must.Eq(t, 1-i, strings.Count(resp.Warnings, `group "vm", task "vm": the constraint on ${attr.driver.vm.`+attribute+
				`} is removed, because an earlier version of this VM needed it`), must.Sprint(resp.Warnings))
		}
		must.Eq(t, 3*(1-i), strings.Count(resp.Warnings, "is removed"))
		stored := c.storedJob(job)
		must.Eq(t, 1, stored.Version)
		must.Eq(t, append(slices.Clone(ownNames), qemu, now), constraintsOfVM(stored.TaskGroups[0]))
		must.SliceContains(t, stored.TaskGroups[0].Constraints, own[3])
		changed = stored
	}

	// A new group has no earlier config.
	changed = c.storedJob(job).Copy()
	group := changed.TaskGroups[0].Copy()
	group.Name = "second"
	group.Constraints = append(group.Constraints, &structs.Constraint{LTarget: "${attr.driver.vm.firmware.uefi}", Operand: structs.ConstraintAttributeIsSet})
	changed.TaskGroups = append(changed.TaskGroups, group)
	_, err = c.registerVMJob(changed)
	must.NoError(t, err)
	must.SliceContains(t, constraintsOfVM(c.storedJob(job).TaskGroups[1]), uefi)

	// An author can write what the servers would add, or what this VM does not
	// need. Nothing moves or goes away when the same file comes again.
	for _, firmware := range []string{"uefi", "bios"} {
		written := vmJob(func(tg *structs.TaskGroup, task *structs.Task) {
			tg.Constraints = []*structs.Constraint{{LTarget: "${attr.driver.vm.firmware.uefi}", Operand: structs.ConstraintAttributeIsSet}}
			tg.Tasks = append(tg.Tasks, otherTask("logs"))
			task.Config["firmware"] = firmware
		})
		for range 2 {
			_, err = c.registerVMJob(written)
			must.NoError(t, err)
			must.Eq(t, 0, c.storedJob(written).Version)
			must.Eq(t, []string{uefi, qemu}, constraintsOfVM(c.storedJob(written).TaskGroups[0]))
		}
	}

	// A revert has the ones of its version.
	_, err = c.revertJob(job, 0)
	must.NoError(t, err)
	must.Eq(t, append(slices.Clone(ownNames), qemu, uefi, old, cni), constraintsOfVM(c.storedJob(job).TaskGroups[0]))
}

// A quota can have a default for memory_max, which a VM cannot have. All other
// tasks and the other defaults keep it.
func TestJobVM_QuotaDefaults(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	must.NoError(t, c.s.State().UpsertQuotaSpecs(structs.MsgTypeTestSetup, 3000, []*structs.QuotaSpec{{
		Name: "team", TaskDefaults: &structs.Resources{CPU: 700, MemoryMB: 512, MemoryMaxMB: 8192},
	}}))
	must.NoError(t, c.s.State().UpsertNamespaces(3001, []*structs.Namespace{{Name: "default", Quota: "team"}}))

	job := vmJob(func(tg *structs.TaskGroup, task *structs.Task) {
		task.Resources = nil
		tg.Tasks = append(tg.Tasks, otherTask("logs"))
	})
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	tasks := c.storedJob(job).TaskGroups[0].Tasks
	must.Eq(t, 0, tasks[0].Resources.MemoryMaxMB)
	must.Eq(t, 512, tasks[0].Resources.MemoryMB)
	must.Eq(t, 700, tasks[0].Resources.CPU)
	must.Eq(t, 8192, tasks[1].Resources.MemoryMaxMB)

	job.TaskGroups[0].Tasks[0].Resources.MemoryMaxMB = 8192
	_, err = c.registerVMJob(job)
	must.ErrorContains(t, err, "resources.memory_max is not possible with a VM")
}

// A webhook can choose another image or add a VM: the name is resolved after
// it. The policies and the validating webhooks see the digest.
func TestJobVM_AfterTheWebhooks(t *testing.T) {
	ci.Parallel(t)

	patch := newTestWebhook(t, func(*admission.ReviewRequest) *admission.ReviewResponse {
		return &admission.ReviewResponse{Allowed: true, Patch: json.RawMessage(
			`[{"op":"replace","path":"/TaskGroups/0/Tasks/0/Config/image","value":"mirror/debian-13"}]`)}
	})
	seen := newTestWebhook(t, func(*admission.ReviewRequest) *admission.ReviewResponse {
		return &admission.ReviewResponse{Allowed: true}
	})
	c, cleanup := vmJobServer(t,
		&config.AdmissionWebhookConfig{Name: "mirror", URL: patch.URL, Mode: config.AdmissionWebhookModeMutate},
		&config.AdmissionWebhookConfig{Name: "seen", URL: seen.URL, Mode: config.AdmissionWebhookModeValidate})
	defer cleanup()
	c.writeVMStore("mirror", func(spec map[string]any) {
		setVMImage(testVMImageDigest2)(spec)
		delete(spec, "default")
	})

	job := vmJob(nil)
	for range 2 {
		_, err := c.registerVMJob(job)
		must.NoError(t, err)
		c.mustRunImage(job, 0, "mirror/debian-13", testVMImageDigest2)
	}
	var reviewed structs.Job
	must.NoError(t, json.Unmarshal((<-seen.reviews).Job, &reviewed))
	must.Eq(t, any(testVMImageDigest2), reviewed.TaskGroups[0].Tasks[0].Config["image_digest"])
}

// A release of Rigger keeps the job as its author wrote it. So an apply of the
// same release takes the image that the source has then, also after a rollback.
func TestJobVM_FromARelease(t *testing.T) {
	ci.Parallel(t)
	r, cleanup := newReleaseTestClient(t)
	defer cleanup()
	waitOperatorKinds(t, r.srv)
	c := &certTest{t: t, s: r.srv, token: r.token}

	// The job alone: the source is not there.
	job := vmJob(nil)
	resource := &structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: job}
	_, err := r.kvApply(r.token, "ci", false, resource)
	must.ErrorContains(t, err, "has no default source of images")

	c.writeVMStore("company", setVMImage(testVMImageDigest))
	_, err = r.kvApply(r.token, "ci", false, resource)
	must.NoError(t, err)
	c.mustRunImage(job, 0, "company/debian-13", testVMImageDigest)

	change := func() string {
		t.Helper()
		resp, err := r.kvApply(r.token, "ci", true, resource)
		must.NoError(t, err)
		must.Len(t, 1, resp.Changes)
		must.Eq(t, "", resp.Changes[0].Error)
		return resp.Changes[0].Action
	}
	must.Eq(t, structs.ReleaseChangeUnchanged, change())
	c.writeVMStore("company", setVMImage(testVMImageDigest2))
	must.Eq(t, structs.ReleaseChangeUpdate, change())
	_, err = r.kvApply(r.token, "ci", false, resource)
	must.NoError(t, err)
	c.mustRunImage(job, 1, "company/debian-13", testVMImageDigest2)
}

// A state that cannot be read is no fault of the job.
func TestJobVM_ServerError(t *testing.T) {
	ci.Parallel(t)
	err := vmError("vm", "vm", asServerError(errors.New("lookup failed")))
	must.EqError(t, err, `group "vm", task "vm": lookup failed`)
	must.False(t, structs.IsErrRPCCoded(refused(err)))
}

// A job can have thousands of VMs, so the stored versions are not read for each of them.
func TestStoredVMImages(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	stored := c.storedJob(job).Copy()
	image, err := structs.ParseVMTaskConfig(stored.TaskGroups[0].Tasks[0].Config)
	must.NoError(t, err)
	other := &structs.VMTaskConfig{Image: image.Image, ImageDigest: "sha256:" + strings.Repeat("0", 64)}

	snap, err := c.s.State().Snapshot()
	must.NoError(t, err)
	isStored := storedVMImages(snap, stored)
	found, err := isStored(image)
	must.NoError(t, err)
	must.True(t, found)
	stored.ID = "a job that is not stored" // a second look would find nothing
	found, err = isStored(image)
	must.NoError(t, err)
	must.True(t, found)
	found, err = isStored(other)
	must.NoError(t, err)
	must.False(t, found)
}

// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	docker "github.com/fsouza/go-dockerclient"
	"github.com/hashicorp/go-set"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// Only the containers of this node are removed: another client can use the same Docker
// daemon.
func TestReconciler_OwnNodeOnly(t *testing.T) {
	ci.Parallel(t)
	own, other := uuid.Generate(), uuid.Generate()
	daemon := newFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request, call string) {
		if call != "GET /containers/json" {
			return
		}
		mounts := []docker.APIMount{{Destination: "/alloc"}, {Destination: "/local"}, {Destination: "/secrets"}}
		_ = json.NewEncoder(w).Encode([]docker.APIContainers{
			{ID: "own", Labels: map[string]string{dockerLabelAllocID: "a1", dockerLabelNodeID: own}},
			{ID: "other", Labels: map[string]string{dockerLabelAllocID: "a2", dockerLabelNodeID: other}},
			{ID: "unknown", Labels: map[string]string{dockerLabelAllocID: "a3"}},
			{ID: "alike", Names: []string{"/redis-" + uuid.Generate()}, Mounts: mounts},
		})
	})
	d := daemon.driver(t)
	d.clientConfig = &base.ClientDriverConfig{NodeID: own}
	must.NoError(t, newReconciler(d).removeDanglingContainersIteration())
	must.Eq(t, 1, daemon.count("DELETE /containers/own"))
	must.Eq(t, 1, daemon.count("DELETE "))
}

// A stopped container that could not be removed with its task is removed later, unless
// gc.container keeps the containers. One that waits for its start is no leftover, and a
// pause container that is there at the start of the client can belong to an allocation.
func TestReconciler_StoppedContainer(t *testing.T) {
	ci.Parallel(t)
	for _, remove := range []bool{true, false} {
		t.Run(fmt.Sprintf("gc.container=%v", remove), func(t *testing.T) {
			var refused atomic.Bool
			daemon := newFakeDaemon(t, func(w http.ResponseWriter, r *http.Request, call string) {
				switch call {
				case "GET /containers/c1/json":
					fmt.Fprint(w, `{"Id":"c1","State":{"Running":false}}`)
				case "DELETE /containers/c1":
					if refused.CompareAndSwap(false, true) {
						http.Error(w, `{"message":"device or resource busy"}`, http.StatusInternalServerError)
					}
				case "GET /containers/json":
					labels := map[string]string{dockerLabelAllocID: "a1", dockerLabelNodeID: "n1"}
					containers := []docker.APIContainers{{ID: "run", State: "running", Labels: labels}}
					if r.URL.Query().Get("all") == "1" {
						containers = append(containers,
							docker.APIContainers{ID: "c1", State: "exited", Labels: labels},
							docker.APIContainers{ID: "new", State: "created", Labels: labels},
							docker.APIContainers{ID: "pause", State: "exited", Labels: labels, Names: []string{"/" + pauseContainerName("a1")}},
							docker.APIContainers{ID: "other", State: "exited"})
					}
					_ = json.NewEncoder(w).Encode(containers)
				}
			})
			d := daemon.driver(t)
			d.clientConfig = &base.ClientDriverConfig{NodeID: "n1"}
			d.config.GC.Container = remove
			h := fakeHandle(t, daemon)
			h.removeContainerOnExit = remove
			d.tasks.Set("t1", h)
			r := newReconciler(d)
			must.NoError(t, r.removeDanglingContainersIteration())
			must.Eq(t, 0, daemon.count("DELETE /containers/c1")) // the task is there

			must.NoError(t, d.DestroyTask("t1", false))
			must.NoError(t, r.removeDanglingContainersIteration())
			want := 0
			if remove {
				want = 2
			}
			must.Eq(t, want, daemon.count("DELETE /containers/c1"))
			must.Eq(t, 2, daemon.count("DELETE /containers/run"))
			must.Eq(t, want+2, daemon.count("DELETE "))
		})
	}
}

// Both kinds of containers carry the ID of the node, whatever the job says.
func TestDriver_NodeLabel(t *testing.T) {
	ci.Parallel(t)
	d := NewDockerDriver(context.Background(), testlog.HCLogger(t)).(*Driver)
	d.config = &DriverConfig{}
	d.clientConfig = &base.ClientDriverConfig{NodeID: "n1"}
	task := &drivers.TaskConfig{Name: "web", AllocID: "a1", AllocDir: t.TempDir(), Resources: basicResources, Env: map[string]string{}}
	c, err := d.createContainerConfig(task, &TaskConfig{CapDrop: []string{"all"}, Labels: map[string]string{dockerLabelNodeID: "x"}}, "i")
	must.NoError(t, err)
	must.Eq(t, "n1", c.Config.Labels[dockerLabelNodeID])
	pause, err := d.createSandboxContainerConfig("a1", &drivers.NetworkCreateRequest{})
	must.NoError(t, err)
	must.Eq(t, "n1", pause.Config.Labels[dockerLabelNodeID])
}

// TestDanglingContainerRemoval_normal asserts containers without corresponding tasks
// are removed after the creation grace period.
func TestDanglingContainerRemoval_normal(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)

	// start two containers: one tracked nomad container, and one unrelated container
	task, cfg, _ := dockerTask(t)
	must.NoError(t, task.EncodeConcreteDriverConfig(cfg))

	dockerClient, d, handle, cleanup := dockerSetup(t, task, nil)
	t.Cleanup(cleanup)

	// wait for task to start
	must.NoError(t, d.WaitUntilStarted(task.ID, 5*time.Second))

	loadBusybox(t, dockerClient)
	nonNomadContainer, err := dockerClient.CreateContainer(docker.CreateContainerOptions{
		Name: "mytest-image-" + uuid.Generate(),
		Config: &docker.Config{
			Image: cfg.Image,
			Cmd:   append([]string{cfg.Command}, cfg.Args...),
		},
	})
	must.NoError(t, err)
	t.Cleanup(func() {
		_ = dockerClient.RemoveContainer(docker.RemoveContainerOptions{
			ID:    nonNomadContainer.ID,
			Force: true,
		})
	})

	err = dockerClient.StartContainer(nonNomadContainer.ID, nil)
	must.NoError(t, err)

	untrackedNomadContainer, err := dockerClient.CreateContainer(docker.CreateContainerOptions{
		Name: "mytest-image-" + uuid.Generate(),
		Config: &docker.Config{
			Image: cfg.Image,
			Cmd:   append([]string{cfg.Command}, cfg.Args...),
			Labels: map[string]string{
				dockerLabelAllocID: uuid.Generate(),
				dockerLabelNodeID:  "",
			},
		},
	})
	must.NoError(t, err)
	t.Cleanup(func() {
		_ = dockerClient.RemoveContainer(docker.RemoveContainerOptions{
			ID:    untrackedNomadContainer.ID,
			Force: true,
		})
	})

	err = dockerClient.StartContainer(untrackedNomadContainer.ID, nil)
	must.NoError(t, err)

	dd := d.Impl().(*Driver)

	reconciler := newReconciler(dd)
	trackedContainers := set.From([]string{handle.containerID})

	tracked := reconciler.trackedContainers()
	must.Contains[string](t, handle.containerID, tracked)
	must.NotContains[string](t, untrackedNomadContainer.ID, tracked)
	must.NotContains[string](t, nonNomadContainer.ID, tracked)

	// assert tracked containers should never be untracked
	untracked, err := reconciler.untrackedContainers(trackedContainers, time.Now())
	must.NoError(t, err)
	must.NotContains[string](t, handle.containerID, untracked)
	must.NotContains[string](t, nonNomadContainer.ID, untracked)
	must.Contains[string](t, untrackedNomadContainer.ID, untracked)

	// assert we recognize nomad containers with appropriate cutoff
	untracked, err = reconciler.untrackedContainers(set.New[string](0), time.Now())
	must.NoError(t, err)
	must.Contains[string](t, handle.containerID, untracked)
	must.Contains[string](t, untrackedNomadContainer.ID, untracked)
	must.NotContains[string](t, nonNomadContainer.ID, untracked)

	// but ignore if creation happened before cutoff
	untracked, err = reconciler.untrackedContainers(set.New[string](0), time.Now().Add(-1*time.Minute))
	must.NoError(t, err)
	must.NotContains[string](t, handle.containerID, untracked)
	must.NotContains[string](t, untrackedNomadContainer.ID, untracked)
	must.NotContains[string](t, nonNomadContainer.ID, untracked)

	// a full integration tests to assert that containers are removed
	prestineDriver := dockerDriverHarness(t, nil).Impl().(*Driver)
	prestineDriver.config.GC.Container = false // other tests have stopped containers
	prestineDriver.config.GC.DanglingContainers = ContainerGCConfig{
		Enabled:       true,
		period:        1 * time.Second,
		CreationGrace: 0 * time.Second,
	}
	nReconciler := newReconciler(prestineDriver)

	err = nReconciler.removeDanglingContainersIteration()
	must.NoError(t, err)

	_, err = dockerClient.InspectContainerWithOptions(docker.InspectContainerOptions{ID: nonNomadContainer.ID})
	must.NoError(t, err)

	_, err = dockerClient.InspectContainerWithOptions(docker.InspectContainerOptions{ID: handle.containerID})
	must.ErrorContains(t, err, NoSuchContainerError)

	_, err = dockerClient.InspectContainerWithOptions(docker.InspectContainerOptions{ID: untrackedNomadContainer.ID})
	must.ErrorContains(t, err, NoSuchContainerError)
}

var (
	dockerNetRe = regexp.MustCompile(`/var/run/docker/netns/[[:xdigit:]]`)
)

func TestDanglingContainerRemoval_network(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	testutil.RequireLinux(t) // bridge implies linux

	dd := dockerDriverHarness(t, nil).Impl().(*Driver)
	reconciler := newReconciler(dd)

	// create a pause container
	allocID := uuid.Generate()
	spec, created, err := dd.CreateNetwork(allocID, &drivers.NetworkCreateRequest{
		Hostname: "hello",
	})
	must.NoError(t, err)
	must.True(t, created)
	must.RegexMatch(t, dockerNetRe, spec.Path)
	id := spec.Labels[dockerNetSpecLabelKey]

	// execute reconciliation
	err = reconciler.removeDanglingContainersIteration()
	must.NoError(t, err)

	dockerClient := newTestDockerClient(t)
	c, iErr := dockerClient.InspectContainerWithOptions(docker.InspectContainerOptions{ID: id})
	must.NoError(t, iErr)
	must.Eq(t, "running", c.State.Status)
	fmt.Println("state", c.State)

	// cleanup pause container
	err = dd.DestroyNetwork(allocID, spec)
	must.NoError(t, err)
}

// TestDanglingContainerRemoval_Stopped asserts stopped containers without
// corresponding tasks are removed after the creation grace period, but not when
// gc.container keeps the containers.
func TestDanglingContainerRemoval_Stopped(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)

	_, cfg, _ := dockerTask(t)

	dockerClient := newTestDockerClient(t)
	loadBusybox(t, dockerClient)
	container, err := dockerClient.CreateContainer(docker.CreateContainerOptions{
		Name: "mytest-image-" + uuid.Generate(),
		Config: &docker.Config{
			Image: cfg.Image,
			Cmd:   append([]string{cfg.Command}, cfg.Args...),
			Labels: map[string]string{
				dockerLabelAllocID: uuid.Generate(),
				dockerLabelNodeID:  "",
			},
		},
	})
	must.NoError(t, err)
	t.Cleanup(func() {
		_ = dockerClient.RemoveContainer(docker.RemoveContainerOptions{
			ID:    container.ID,
			Force: true,
		})
	})

	err = dockerClient.StartContainer(container.ID, nil)
	must.NoError(t, err)

	err = dockerClient.StopContainer(container.ID, 60)
	must.NoError(t, err)

	dd := dockerDriverHarness(t, nil).Impl().(*Driver)
	reconciler := newReconciler(dd)

	tracked := reconciler.trackedContainers()
	must.NotContains[string](t, container.ID, tracked)
	untracked, err := reconciler.untrackedContainers(set.New[string](0), time.Now())
	must.NoError(t, err)
	must.Contains[string](t, container.ID, untracked)

	// assert we ignore the stopped one
	dd.config.GC.Container = false
	reconciler = newReconciler(dd)
	checkUntracked := func() error {
		untracked, err := reconciler.untrackedContainers(set.New[string](0), time.Now())
		must.NoError(t, err)
		if untracked.Contains(container.ID) {
			return fmt.Errorf("container ID %s in untracked set: %v", container.ID, untracked.Slice())
		}
		return nil
	}

	// retry because it's slower on windows :\
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(checkUntracked),
		wait.Timeout(time.Second),
		wait.Gap(100*time.Millisecond),
	))

	// if we start container again, it'll be marked as untracked
	must.NoError(t, dockerClient.StartContainer(container.ID, nil))

	untracked, err = reconciler.untrackedContainers(set.New[string](0), time.Now())
	must.NoError(t, err)
	must.Contains[string](t, container.ID, untracked)
}

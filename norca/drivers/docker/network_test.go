// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/assert"
)

func TestDriver_createSandboxContainerConfig(t *testing.T) {
	ci.Parallel(t)
	testCases := []struct {
		inputAllocID              string
		inputNetworkCreateRequest *drivers.NetworkCreateRequest
		expectedOutputOpts        *docker.CreateContainerOptions
		name                      string
	}{
		{
			inputAllocID: "768b5e8c-a52e-825c-d564-51100230eb62",
			inputNetworkCreateRequest: &drivers.NetworkCreateRequest{
				Hostname: "",
			},
			expectedOutputOpts: &docker.CreateContainerOptions{
				Name: "nomad_init_768b5e8c-a52e-825c-d564-51100230eb62",
				Config: &docker.Config{
					Image: "gcr.io/google_containers/pause-amd64:3.1",
					Labels: map[string]string{
						dockerLabelAllocID: "768b5e8c-a52e-825c-d564-51100230eb62",
						dockerLabelNodeID:  "",
					},
				},
				HostConfig: &docker.HostConfig{
					NetworkMode:   "none",
					RestartPolicy: docker.RestartUnlessStopped(),
				},
			},
			name: "no input hostname",
		},
		{
			inputAllocID: "768b5e8c-a52e-825c-d564-51100230eb62",
			inputNetworkCreateRequest: &drivers.NetworkCreateRequest{
				Hostname: "linux",
			},
			expectedOutputOpts: &docker.CreateContainerOptions{
				Name: "nomad_init_768b5e8c-a52e-825c-d564-51100230eb62",
				Config: &docker.Config{
					Image:    "gcr.io/google_containers/pause-amd64:3.1",
					Hostname: "linux",
					Labels: map[string]string{
						dockerLabelAllocID: "768b5e8c-a52e-825c-d564-51100230eb62",
						dockerLabelNodeID:  "",
					},
				},
				HostConfig: &docker.HostConfig{
					NetworkMode:   "none",
					RestartPolicy: docker.RestartUnlessStopped(),
				},
			},
			name: "supplied input hostname",
		},
	}

	d := &Driver{
		config: &DriverConfig{
			InfraImage: "gcr.io/google_containers/pause-amd64:3.1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actualOutput, err := d.createSandboxContainerConfig(tc.inputAllocID, tc.inputNetworkCreateRequest)
			assert.Nil(t, err, tc.name)
			assert.Equal(t, tc.expectedOutputOpts, actualOutput, tc.name)
		})
	}
}

// A pause container that runs already is taken over, and is not a dangling one then.
func TestDriver_CreateNetwork_Existing(t *testing.T) {
	ci.Parallel(t)
	daemon := newFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request, call string) {
		switch call {
		case "GET /containers/json":
			fmt.Fprint(w, `[{"Id":"p1","Names":["/nomad_init_a1"]}]`)
		case "GET /containers/p1/json":
			fmt.Fprint(w, `{"Id":"p1","State":{"Running":true},"NetworkSettings":{"SandboxKey":"/run/x"}}`)
		case "GET /images/pause:1/json":
			fmt.Fprint(w, `{"Id":"i1"}`)
		}
	})
	d := daemon.driver(t)
	spec, created, err := d.CreateNetwork("a1", &drivers.NetworkCreateRequest{})
	must.NoError(t, err)
	must.False(t, created)
	must.Eq(t, "/run/x", spec.Path)
	must.True(t, d.trackedContainers().Contains("p1"))
}

func TestDriver_CreateNetwork_StartFails(t *testing.T) {
	ci.Parallel(t)
	daemon := newFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request, call string) {
		switch call {
		case "GET /containers/json":
			fmt.Fprint(w, `[]`)
		case "POST /containers/create":
			fmt.Fprint(w, `{"Id":"p1"}`)
		case "GET /images/pause:1/json":
			fmt.Fprint(w, `{"Id":"i1"}`)
		case "POST /containers/p1/start":
			http.Error(w, "no such runtime", http.StatusBadRequest)
		}
	})
	_, _, err := daemon.driver(t).CreateNetwork("a1", &drivers.NetworkCreateRequest{})
	must.ErrorContains(t, err, "no such runtime")
	must.Eq(t, 1, daemon.count("DELETE /containers/p1"))
}

// Without the spec, the pause container is found by its name and its allocation: also one
// that does not run, and not a task with a name like that.
func TestDriver_DestroyNetwork_NoSpec(t *testing.T) {
	ci.Parallel(t)
	daemon := newFakeDaemon(t, func(w http.ResponseWriter, r *http.Request, call string) {
		if call != "GET /containers/json" {
			return
		}
		out := `{"Id":"t1","Names":["/nomad_init_x-a1"],"Labels":{"com.hashicorp.nomad.alloc_id":"a1"}}`
		if r.URL.Query().Get("all") == "1" {
			out += `,{"Id":"p1","Names":["/nomad_init_a1"],"Labels":{"com.hashicorp.nomad.alloc_id":"a1"}}`
		}
		fmt.Fprint(w, "["+out+"]")
	})
	d := daemon.driver(t)
	must.NoError(t, d.DestroyNetwork("a1", nil))
	must.Eq(t, 0, daemon.count("DELETE /containers/t1"))
	must.Eq(t, 1, daemon.count("DELETE /containers/p1"))
}

// The pause containers of allocations that run are kept when the Docker daemon came up
// after the client.
func TestDriver_RecoverPauseContainers_DaemonLate(t *testing.T) {
	ci.Parallel(t)
	var away atomic.Bool
	away.Store(true)
	daemon := newFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request, call string) {
		switch {
		case away.Load():
			hangUp(w)
		case call == "GET /containers/json":
			fmt.Fprint(w, `[{"Id":"p1","Names":["/nomad_init_a1"],"Labels":{"com.hashicorp.nomad.alloc_id":"a1"}},
				{"Id":"t1","Names":["/nomad_init_x-a1"],"Labels":{"com.hashicorp.nomad.alloc_id":"a1","com.hashicorp.nomad.node_id":""}}]`)
		}
	})
	d := daemon.driver(t)
	must.Error(t, d.recoverPauseContainers(d.ctx))
	r := newReconciler(d)
	must.Error(t, r.removeDanglingContainersIteration())
	away.Store(false)
	must.NoError(t, r.removeDanglingContainersIteration())
	must.Eq(t, 0, daemon.count("DELETE /containers/p1"))
	must.Eq(t, 1, daemon.count("DELETE /containers/t1"))
}

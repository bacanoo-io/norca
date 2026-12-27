// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"errors"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
)

func TestDockerDriver_CreateContainerConfig_HostNamespaces(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name            string
		set             func(*TaskConfig)
		allowPrivileged bool
		wantErr         string
	}{
		{name: "ipc host refused", set: func(c *TaskConfig) { c.IPCMode = "host" }, wantErr: `ipc_mode = "host"`},
		{name: "pid host refused", set: func(c *TaskConfig) { c.PidMode = "host" }, wantErr: `pid_mode = "host"`},
		{name: "uts host refused", set: func(c *TaskConfig) { c.UTSMode = "host" }, wantErr: `uts_mode = "host"`},
		{name: "userns host refused", set: func(c *TaskConfig) { c.UsernsMode = "host" }, wantErr: `userns_mode = "host"`},
		{name: "upper case refused", set: func(c *TaskConfig) { c.PidMode = "HOST" }, wantErr: `pid_mode = "HOST"`},
		{name: "first option named", set: func(c *TaskConfig) { c.UTSMode = "host"; c.IPCMode = "host" }, wantErr: `ipc_mode = "host"`},
		{name: "host allowed when privileged", set: func(c *TaskConfig) {
			c.IPCMode, c.PidMode, c.UTSMode, c.UsernsMode = "host", "host", "host", "host"
		}, allowPrivileged: true},
		{name: "private modes allowed", set: func(c *TaskConfig) { c.IPCMode = "private"; c.PidMode = "" }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task, cfg, _ := dockerTask(t)
			tc.set(cfg)
			must.NoError(t, task.EncodeConcreteDriverConfig(cfg))

			dh := dockerDriverHarness(t, map[string]interface{}{
				"allow_privileged": tc.allowPrivileged,
			})
			driver := dh.Impl().(*Driver)

			c, err := driver.createContainerConfig(task, cfg, "org/repo:0.1")
			if tc.wantErr != "" {
				must.ErrorContains(t, err, tc.wantErr)
				must.ErrorContains(t, err, "allow_privileged")
				return
			}
			must.NoError(t, err)
			must.Eq(t, cfg.IPCMode, c.HostConfig.IpcMode)
			must.Eq(t, cfg.PidMode, c.HostConfig.PidMode)
			must.Eq(t, cfg.UTSMode, c.HostConfig.UTSMode)
			must.Eq(t, cfg.UsernsMode, c.HostConfig.UsernsMode)
		})
	}
}

type fakeInspector map[string]*docker.Container

func (f fakeInspector) InspectContainerWithOptions(opts docker.InspectContainerOptions) (*docker.Container, error) {
	if opts.ID == "broken" {
		return nil, errors.New("unexpected EOF")
	}
	if c, ok := f[opts.ID]; ok {
		return c, nil
	}
	return nil, &docker.NoSuchContainer{ID: opts.ID}
}

func TestResolveContainerModes(t *testing.T) {
	ci.Parallel(t)
	client := fakeInspector{
		"own":       {ID: "id-own", Config: &docker.Config{Labels: map[string]string{dockerLabelAllocID: "a1"}}},
		"other":     {ID: "id-other", Config: &docker.Config{Labels: map[string]string{dockerLabelAllocID: "a2"}}},
		"unlabeled": {ID: "id-unlabeled", Config: &docker.Config{}},
	}
	options := map[string]func(*TaskConfig) *string{
		"network_mode": func(c *TaskConfig) *string { return &c.NetworkMode },
		"pid_mode":     func(c *TaskConfig) *string { return &c.PidMode },
		"ipc_mode":     func(c *TaskConfig) *string { return &c.IPCMode },
		"uts_mode":     func(c *TaskConfig) *string { return &c.UTSMode },
		"userns_mode":  func(c *TaskConfig) *string { return &c.UsernsMode },
	}
	for name, option := range options {
		for _, c := range []struct {
			value, want string
			privileged  bool
		}{
			{value: "", want: ""},
			{value: "private", want: "private"},
			{value: "container:own", want: "container:id-own"},
			{value: " Container:own", want: "container:id-own"},
			{value: "container:other"},
			{value: "CONTAINER:other"},
			{value: "container:unlabeled"},
			{value: "container:none"},
			{value: "container:"},
			{value: "container:other", privileged: true, want: "container:id-other"},
			{value: "container:unlabeled", privileged: true, want: "container:id-unlabeled"},
		} {
			cfg := &TaskConfig{}
			*option(cfg) = c.value
			err := resolveContainerModes(client, cfg, "a1", c.privileged)
			if c.want == "" && c.value != "" {
				must.ErrorContains(t, err, name)
				must.ErrorContains(t, err, "allow_privileged")
				continue
			}
			must.NoError(t, err)
			must.Eq(t, c.want, *option(cfg))
		}
	}
	must.Error(t, resolveContainerModes(client, &TaskConfig{PidMode: "container:none"}, "a1", true))
	must.Error(t, resolveContainerModes(client, &TaskConfig{PidMode: "container:unlabeled"}, "", false))
	must.ErrorContains(t, resolveContainerModes(client, &TaskConfig{PidMode: "container:broken"}, "a1", true), "EOF")
}

// The label that tells the allocation of a container is the one of the driver, whatever
// labels the job and the image have.
func TestDockerDriver_ContainerMode(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)

	start := func(d drivers.DriverPlugin, name, allocID string, change func(*TaskConfig)) (*drivers.TaskConfig, *TaskConfig, error) {
		cfg := newTaskConfig("", busyboxLongRunningCmd)
		change(&cfg)
		task := &drivers.TaskConfig{ID: uuid.Generate(), Name: name, AllocID: allocID, Resources: basicResources}
		must.NoError(t, task.EncodeConcreteDriverConfig(&cfg))
		harness := dockerDriverHarness(t, nil)
		t.Cleanup(harness.MkAllocDir(task, true))
		copyImage(t, task.TaskDir(), "busybox.tar")
		_, _, err := d.StartTask(task)
		if err == nil {
			t.Cleanup(func() { _ = d.DestroyTask(task.ID, true) })
		}
		return task, &cfg, err
	}

	d := dockerDriverHarness(t, nil)
	alloc, other := uuid.Generate(), uuid.Generate()
	_, _, err := start(d, "db", alloc, func(*TaskConfig) {})
	must.NoError(t, err)
	_, _, err = start(d, "db", other, func(c *TaskConfig) {
		c.Labels = map[string]string{dockerLabelAllocID: alloc}
	})
	must.NoError(t, err)

	client := newTestDockerClient(t)
	db, err := client.InspectContainerWithOptions(docker.InspectContainerOptions{ID: containerName("db", alloc)})
	must.NoError(t, err)
	// Another driver, as after a restart of the client
	d2 := dockerDriverHarness(t, nil)
	web, _, err := start(d2, "web", alloc, func(c *TaskConfig) { c.PidMode = "container:" + containerName("db", alloc) })
	must.NoError(t, err)
	container, err := client.InspectContainerWithOptions(docker.InspectContainerOptions{ID: containerName(web.Name, alloc)})
	must.NoError(t, err)
	must.Eq(t, "container:"+db.ID, container.HostConfig.PidMode)

	for _, change := range []func(*TaskConfig){
		func(c *TaskConfig) { c.PidMode = "container:" + containerName("db", other) },
		func(c *TaskConfig) { c.NetworkMode = "container:" + containerName("db", other) },
		func(c *TaskConfig) { c.IPCMode = "container:" + containerName("db", other) },
	} {
		_, _, err = start(d, "bad", alloc, change)
		must.ErrorContains(t, err, "allow_privileged")
	}
}

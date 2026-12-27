// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/shoenig/test/must"
)

func TestDriverConfig_LogConfig(t *testing.T) {
	ci.Parallel(t)
	options := map[string]string{"tag": "web"}
	for _, c := range []struct {
		name  string
		allow []string
		job   DockerLogging
		want  string // the driver and its option, empty when the task is refused
	}{
		{name: "no list, type", job: DockerLogging{Type: "syslog"}, want: "syslog "},
		{name: "no list, driver", job: DockerLogging{Driver: "syslog", Config: options}, want: "syslog web"},
		{name: "no list, options only", job: DockerLogging{Config: options}, want: " web"},
		{name: "no list, nothing", want: "journald operator"},

		{name: "nothing in the job", allow: []string{"json-file"}, want: "journald operator"},
		{name: "empty block", allow: []string{"json-file"}, job: DockerLogging{Config: map[string]string{}}, want: "journald operator"},
		{name: "allowed type", allow: []string{"json-file", "local"}, job: DockerLogging{Type: "local", Config: options}, want: "local web"},
		{name: "allowed driver", allow: []string{"json-file", "local"}, job: DockerLogging{Driver: "local"}, want: "local "},
		{name: "type counts before driver", allow: []string{"local"}, job: DockerLogging{Type: "local", Driver: "syslog"}, want: "local "},

		{name: "other type", allow: []string{"json-file", "local"}, job: DockerLogging{Type: "syslog"}},
		{name: "other driver", allow: []string{"json-file", "local"}, job: DockerLogging{Driver: "syslog"}},
		{name: "allowed driver behind another type", allow: []string{"json-file", "local"}, job: DockerLogging{Type: "syslog", Driver: "local"}},
		{name: "upper case", allow: []string{"json-file", "local"}, job: DockerLogging{Type: "Local"}},
		{name: "default of the plugin with own options", allow: []string{"json-file", "local"}, job: DockerLogging{Type: "journald", Config: options}},
		{name: "options only", allow: []string{"json-file", "local"}, job: DockerLogging{Config: options}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := &DriverConfig{AllowLogDrivers: c.allow, Logging: LoggingConfig{Type: "journald", Config: map[string]string{"tag": "operator"}}}
			got, err := d.logConfig(c.job)
			if c.want == "" {
				must.ErrorContains(t, err, "allow_log_drivers")
				must.ErrorContains(t, err, "json-file, local")
				return
			}
			must.NoError(t, err)
			must.Eq(t, c.want, got.Type+" "+got.Config["tag"])
		})
	}
}

// TestDriver_StartTask_AllowLogDrivers checks that a task with a log driver that is not
// allowed fails for good, and that the one of the plugin runs.
func TestDriver_StartTask_AllowLogDrivers(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)

	task, cfg, _ := dockerTask(t)
	cfg.Logging = DockerLogging{Driver: "syslog"}
	must.NoError(t, task.EncodeConcreteDriverConfig(cfg))
	options := map[string]any{"allow_log_drivers": []string{"local"}}
	d := dockerDriverHarness(t, options)
	defer d.MkAllocDir(task, true)()
	copyImage(t, task.TaskDir(), "busybox.tar")
	_, _, err := d.StartTask(task)
	must.ErrorContains(t, err, "allow_log_drivers")
	must.False(t, structs.IsRecoverable(err))

	task, _, _ = dockerTask(t)
	client, _, handle, cleanup := dockerSetup(t, task, options)
	defer cleanup()
	container, err := client.InspectContainer(handle.containerID)
	must.NoError(t, err)
	must.Eq(t, "json-file", container.HostConfig.LogConfig.Type)
}

func TestConfig_AllowLogDrivers(t *testing.T) {
	ci.Parallel(t)
	for value, valid := range map[string]bool{
		"json-file": true, "none": true, "grafana/loki-docker-driver:latest": true, "registry:5000/a/b_c:1.0": true,
		"": false, " json-file": false, "json-file,local": false, "*": false, "json*": false,
	} {
		config := DriverConfig{AllowLogDrivers: []string{value}}
		var data []byte
		must.NoError(t, base.MsgPackEncode(&data, &config))
		ctx, cancel := context.WithCancel(context.Background())
		err := NewDockerDriver(ctx, testlog.HCLogger(t)).(*Driver).SetConfig(&base.Config{PluginConfig: data})
		cancel()
		if valid {
			must.NoError(t, err, must.Sprint(value))
		} else {
			must.ErrorContains(t, err, "allow_log_drivers", must.Sprint(value))
		}
	}
}

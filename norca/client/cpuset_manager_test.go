// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"os"
	"runtime"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/mock"
	agentconsul "github.com/bacanoo-io/norca/norca/command/agent/consul"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/catalog"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/singleton"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/shoenig/test/must"
)

// TestClient_CgroupSetupFailure checks that a root agent outside dev mode
// does not start when its cgroup parent cannot be set up, and that the error
// names the cgroup path. It tries for about 10 seconds first.
func TestClient_CgroupSetupFailure(t *testing.T) {
	ci.Parallel(t)
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("cgroups are set up only by a root agent on Linux")
	}

	conf, cleanup := config.TestClientConfig(t)
	t.Cleanup(cleanup)
	logger := testlog.HCLogger(t)
	conf.Logger = logger
	conf.PluginLoader = catalog.TestPluginLoaderWithOptions(t, "", conf.Options, nil)
	conf.PluginSingletonLoader = singleton.NewSingletonLoader(logger, conf.PluginLoader)
	conf.DevMode = false
	conf.CgroupsOptional = false
	// cgroup.procs is a file in every cgroup: no cgroup can be made under it
	conf.CgroupParent = "cgroup.procs/" + uuid.Short()

	c, err := NewClient(conf, agentconsul.NewMockCatalog(logger), nil,
		mock.NewServiceRegistrationHandler(logger), nil)
	if c != nil {
		_ = c.Shutdown()
	}
	must.Nil(t, c)
	must.ErrorContains(t, err, "client cannot run tasks without its cgroups")
	must.ErrorContains(t, err, "cgroup.procs/")
	must.ErrorContains(t, err, "after 8 tries")
}

func TestClient_CgroupsRequired(t *testing.T) {
	ci.Parallel(t)

	root := runtime.GOOS != "windows" && os.Geteuid() == 0
	must.Eq(t, root, cgroupsRequired(&config.Config{}))
	must.False(t, cgroupsRequired(&config.Config{DevMode: true}))
	must.False(t, cgroupsRequired(&config.Config{CgroupsOptional: true}))
}

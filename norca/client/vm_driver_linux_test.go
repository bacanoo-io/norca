// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/catalog"
	nconfig "github.com/bacanoo-io/norca/norca/norca/structs/config"
)

// A node whose agent says nothing of VMs looks to the scheduler as one that has no driver for
// them, also with libvirt on it.
func TestVMDriver_OffByDefault(t *testing.T) {
	ci.Parallel(t)

	attributes := func(isDenied bool, configs ...*nconfig.PluginConfig) map[string]string {
		options := map[string]string{"fingerprint.denylist": "env_aws,env_azure,env_digitalocean,env_gce,network"}
		if isDenied {
			options["driver.denylist"] = "vm"
		}
		c, cleanup := TestClient(t, func(c *config.Config) {
			c.Options = options
			c.PluginLoader = catalog.TestPluginLoaderWithOptions(t, "", options, configs)
		})
		defer func() { must.NoError(t, cleanup()) }()
		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool {
				drivers := c.Node().Drivers
				return drivers["exec2"] != nil && (isDenied || drivers["vm"] != nil)
			}),
			wait.Timeout(30*time.Second), wait.Gap(20*time.Millisecond)))
		node := c.Node()
		if isDenied {
			must.MapNotContainsKey(t, node.Drivers, "vm")
		} else {
			must.False(t, node.Drivers["vm"].Detected)
			must.False(t, node.Drivers["vm"].Healthy)
			must.MapEmpty(t, node.Drivers["vm"].Attributes)
		}
		found := maps.Clone(node.Attributes)
		maps.DeleteFunc(found, func(name, _ string) bool {
			must.False(t, strings.HasPrefix(name, "driver.vm") || strings.HasPrefix(name, "unique.driver.vm"), must.Sprint(name))
			return strings.HasPrefix(name, "unique.") || name == "os.signals" // its order is by chance
		})
		return found
	}

	without := attributes(true)
	must.Eq(t, without, attributes(false))
	must.Eq(t, without, attributes(false, &nconfig.PluginConfig{Name: "vm", Config: map[string]any{"enabled": false}}))
}

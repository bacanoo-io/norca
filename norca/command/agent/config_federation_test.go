// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/shoenig/test/must"
)

func parseFederationHCL(t *testing.T, hcl string) (*Config, error) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "federation.hcl")
	must.NoError(t, os.WriteFile(path, []byte(hcl), 0o600))
	parsed, err := ParseConfigFile(path)
	if err != nil {
		return nil, err
	}
	return DefaultConfig().Merge(parsed), nil
}

func TestConfig_FederationBlock(t *testing.T) {
	ci.Parallel(t)

	const block = `
region = "us"
tls {
  rpc = true
}
acl {
  enabled = true
}
server {
  enabled = true
  federation {
    origin         = "eu"
    regions        = ["eu", "us", "ap"]
    origin_servers = ["10.0.0.1:4652"]
    labels         = { tier = "gold" }
    weight         = 100
    allowed_kinds  = ["custom"]
  }
}`

	t.Run("parse", func(t *testing.T) {
		ci.Parallel(t)

		c, err := parseFederationHCL(t, block)
		must.NoError(t, err)
		f := c.Server.Federation
		must.NotNil(t, f)
		must.Eq(t, "eu", f.Origin)
		must.Eq(t, []string{"eu", "us", "ap"}, f.Regions)
		must.Eq(t, []string{"10.0.0.1:4652"}, f.OriginServers)
		must.Eq(t, "gold", f.Labels["tier"])
		must.Eq(t, 100, f.Weight)
		must.Eq(t, []string{"custom"}, f.AllowedKinds)
		must.NoError(t, validateNorcaBlocks(c))
	})

	t.Run("unknown key", func(t *testing.T) {
		ci.Parallel(t)

		_, err := parseFederationHCL(t, `server { federation { origin = "eu"
  regions = ["eu"]
  colour = "red" } }`)
		must.ErrorContains(t, err, "server.federation")
		must.ErrorContains(t, err, "colour")
	})

	t.Run("merge", func(t *testing.T) {
		ci.Parallel(t)

		c, err := parseFederationHCL(t, block)
		must.NoError(t, err)
		second, err := parseFederationHCL(t, `server { federation { origin = "us" } }`)
		must.NoError(t, err)

		merged := c.Merge(second)
		f := merged.Server.Federation
		must.Eq(t, "us", f.Origin)
		must.Eq(t, []string{"eu", "us", "ap"}, f.Regions)
		must.Eq(t, 100, f.Weight)
		must.Eq(t, "gold", f.Labels["tier"])
		// The first file's block is not changed by the merge.
		must.Eq(t, "eu", c.Server.Federation.Origin)
	})

	t.Run("validate needs tls and acl", func(t *testing.T) {
		ci.Parallel(t)

		c, err := parseFederationHCL(t, block)
		must.NoError(t, err)
		c.TLSConfig.EnableRPC = false
		err = validateNorcaBlocks(c)
		must.ErrorContains(t, err, "tls.rpc")

		c.TLSConfig.EnableRPC = true
		c.ACL.Enabled = false
		err = validateNorcaBlocks(c)
		must.ErrorContains(t, err, "acl")

		// A client-only agent has no federation to validate.
		c.Server.Enabled = false
		must.NoError(t, validateNorcaBlocks(c))
	})

	t.Run("validate needs the bus", func(t *testing.T) {
		ci.Parallel(t)

		c, err := parseFederationHCL(t, block)
		must.NoError(t, err)
		c.Server.Bus = &BusConfig{Enabled: pointer.Of(false)}
		err = validateNorcaBlocks(c)
		must.ErrorContains(t, err, "server.federation")
		must.ErrorContains(t, err, "server.bus")

		must.NoError(t, c.normalizeAddrs())
		conf, err := convertServerConfig(c)
		must.Nil(t, conf)
		must.ErrorContains(t, err, "server.bus")

		c.Server.Bus.Enabled = pointer.Of(true)
		must.NoError(t, validateNorcaBlocks(c))
	})

	t.Run("convertServerConfig", func(t *testing.T) {
		ci.Parallel(t)

		c, err := parseFederationHCL(t, block)
		must.NoError(t, err)
		must.NoError(t, c.normalizeAddrs())

		conf, err := convertServerConfig(c)
		must.NoError(t, err)
		must.NotNil(t, conf.Federation)
		must.Eq(t, "eu", conf.Federation.Origin)
		must.Eq(t, []string{"eu", "us", "ap"}, conf.Federation.Regions)
		must.True(t, conf.Bus.Federation)
		must.Eq(t, int64(bus.DefaultFederationMaxBytes), conf.Bus.FederationMaxBytes)

		// The copy is not shared with the agent configuration.
		conf.Federation.Origin = "ap"
		must.Eq(t, "eu", c.Server.Federation.Origin)

		c.TLSConfig.EnableRPC = false
		conf, err = convertServerConfig(c)
		must.Nil(t, conf)
		must.ErrorContains(t, err, "tls.rpc")
	})

	t.Run("no block", func(t *testing.T) {
		ci.Parallel(t)

		c := DevConfig(nil)
		must.NoError(t, c.normalizeAddrs())
		conf, err := convertServerConfig(c)
		must.NoError(t, err)
		must.Nil(t, conf.Federation)
		must.False(t, conf.Bus.Federation)
	})
}

func TestConfig_FederationBudget(t *testing.T) {
	ci.Parallel(t)

	ports := DefaultConfig().Ports

	cfg, err := (&BusConfig{}).toServerConfig(ports, true)
	must.NoError(t, err)
	must.True(t, cfg.Federation)
	must.Eq(t, int64(1<<30), cfg.FederationMaxBytes)

	cfg, err = (&BusConfig{FederationMaxBytes: "512MiB"}).toServerConfig(ports, true)
	must.NoError(t, err)
	must.Eq(t, int64(512<<20), cfg.FederationMaxBytes)

	// Without the block the limit is kept but does not count in the plan.
	cfg, err = (&BusConfig{FederationMaxBytes: "512MiB"}).toServerConfig(ports, false)
	must.NoError(t, err)
	must.False(t, cfg.Federation)
	must.Eq(t, int64(0), cfg.FederationBytes())

	_, err = (&BusConfig{FederationMaxBytes: "lots"}).toServerConfig(ports, true)
	must.ErrorContains(t, err, "bus.federation_max_bytes")

	// The plan must fit into the storage, and the message names the limit.
	_, err = (&BusConfig{MaxStorage: "2GiB", FederationMaxBytes: "1GiB",
		Events: &BusEventsConfig{MaxBytes: "1GiB"}}).toServerConfig(ports, true)
	must.ErrorContains(t, err, "bus.federation_max_bytes")
	_, err = (&BusConfig{MaxStorage: "2GiB", FederationMaxBytes: "1GiB",
		Events: &BusEventsConfig{MaxBytes: "1GiB"}}).toServerConfig(ports, false)
	must.NoError(t, err)

	// A later file sets the limit; one without it keeps it.
	merged := (&BusConfig{FederationMaxBytes: "512MiB"}).Merge(&BusConfig{MaxMemory: "64MiB"})
	must.Eq(t, "512MiB", merged.FederationMaxBytes)
	merged = merged.Merge(&BusConfig{FederationMaxBytes: "256MiB"})
	must.Eq(t, "256MiB", merged.Copy().FederationMaxBytes)
}

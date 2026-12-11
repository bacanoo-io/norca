// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/shoenig/test/must"
)

func TestConfig_Bus_Parse(t *testing.T) {
	ci.Parallel(t)

	hcl := `
ports {
  bus         = 5649
  bus_cluster = 5650
}
server {
  enabled = true
  bus {
    enabled         = true
    max_memory      = "128MiB"
    max_storage     = "2GiB"
    max_payload     = "2MiB"
    max_connections = 500

    reader_compact_threshold = 300
  }
}`
	path := filepath.Join(t.TempDir(), "bus.hcl")
	must.NoError(t, os.WriteFile(path, []byte(hcl), 0o600))
	parsed, err := ParseConfigFile(path)
	must.NoError(t, err)

	c := DefaultConfig().Merge(parsed)
	must.Eq(t, 5649, c.Ports.Bus)
	must.Eq(t, 5650, c.Ports.BusCluster)

	blocks, err := convertNorcaServerBlocks(c.Server, c.Ports)
	must.NoError(t, err)
	cfg := blocks.bus
	must.True(t, cfg.Enabled)
	must.Eq(t, 5649, cfg.Port)
	must.Eq(t, 5650, cfg.ClusterPort)
	must.Eq(t, int64(128<<20), cfg.MaxMemory)
	must.Eq(t, int64(2<<30), cfg.MaxStorage)
	must.Eq(t, int32(2<<20), cfg.MaxPayload)
	must.Eq(t, 500, cfg.MaxConnections)
	must.Eq(t, 300, cfg.ReaderCompactThreshold)

	// Unknown keys are refused.
	must.NoError(t, os.WriteFile(path, []byte(`server { bus { max_msgs = 1 } }`), 0o600))
	_, err = ParseConfigFile(path)
	must.ErrorContains(t, err, "max_msgs")
}

func TestConfig_Bus_Defaults(t *testing.T) {
	ci.Parallel(t)

	// Without a bus block the bus is enabled on the default ports.
	c := DefaultConfig()
	blocks, err := convertNorcaServerBlocks(c.Server, c.Ports)
	must.NoError(t, err)
	must.True(t, blocks.bus.Enabled)
	must.Eq(t, bus.DefaultPort, blocks.bus.Port)
	must.Eq(t, bus.DefaultClusterPort, blocks.bus.ClusterPort)
	must.Eq(t, int64(bus.DefaultMaxStorage), blocks.bus.MaxStorage)
	must.Eq(t, bus.DefaultReaderCompactThreshold, blocks.bus.ReaderCompactThreshold)

	// enabled = false turns it off; a later file merges field by field.
	off := (&BusConfig{Enabled: pointer.Of(false)}).Merge(&BusConfig{MaxMemory: "64MiB"})
	cfg, err := off.toServerConfig(c.Ports, false)
	must.NoError(t, err)
	must.False(t, cfg.Enabled)
	must.Eq(t, int64(64<<20), cfg.MaxMemory)

	// The compaction threshold: a later file sets it, one without it (0)
	// keeps it, and 0 left in the end is the default.
	set := (&BusConfig{}).Merge(&BusConfig{ReaderCompactThreshold: 50})
	must.Eq(t, 50, set.ReaderCompactThreshold)
	kept := set.Merge(&BusConfig{MaxMemory: "64MiB"})
	must.Eq(t, 50, kept.ReaderCompactThreshold)
	must.Eq(t, 50, kept.Copy().ReaderCompactThreshold)
	cfg, err = kept.toServerConfig(c.Ports, false)
	must.NoError(t, err)
	must.Eq(t, 50, cfg.ReaderCompactThreshold)
	cfg, err = (&BusConfig{ReaderCompactThreshold: 0}).toServerConfig(c.Ports, false)
	must.NoError(t, err)
	must.Eq(t, bus.DefaultReaderCompactThreshold, cfg.ReaderCompactThreshold)
}

func TestConfig_Bus_Invalid(t *testing.T) {
	ci.Parallel(t)

	ports := DefaultConfig().Ports
	for name, b := range map[string]*BusConfig{
		"memory":      {MaxMemory: "lots"},
		"payload":     {MaxPayload: "128MiB"},
		"connections": {MaxConnections: -1},
	} {
		_, err := b.toServerConfig(ports, false)
		must.Error(t, err, must.Sprint(name))
	}

	_, err := (&BusConfig{ReaderCompactThreshold: -1}).toServerConfig(ports, false)
	must.ErrorContains(t, err, "bus.reader_compact_threshold must be positive")

	same := ports.Copy()
	same.BusCluster = same.Bus
	_, err = (&BusConfig{}).toServerConfig(same, false)
	must.ErrorContains(t, err, "must differ")
}

func TestConfig_Bus_Events(t *testing.T) {
	ci.Parallel(t)

	hcl := `
server {
  enabled = true
  bus {
    max_storage = "8GiB"
    events {
      subject_prefix = "norca.events"
      max_age        = "24h"
      max_bytes      = "2GiB"
      max_consumers  = 16
      topics         = ["Job", "Allocation"]
    }
  }
}`
	path := filepath.Join(t.TempDir(), "bus.hcl")
	must.NoError(t, os.WriteFile(path, []byte(hcl), 0o600))
	parsed, err := ParseConfigFile(path)
	must.NoError(t, err)
	c := DefaultConfig().Merge(parsed)
	blocks, err := convertNorcaServerBlocks(c.Server, c.Ports)
	must.NoError(t, err)
	ev := blocks.bus.Events
	must.True(t, ev.Enabled)
	must.Eq(t, "norca.events", ev.SubjectPrefix)
	must.Eq(t, 24*time.Hour, ev.MaxAge)
	must.Eq(t, int64(2<<30), ev.MaxBytes)
	must.Eq(t, 16, ev.MaxConsumers)
	must.Eq(t, []string{"Job", "Allocation"}, ev.Topics)

	// Without events.max_bytes the stream takes at most a quarter of the
	// storage.
	small, err := (&BusConfig{MaxStorage: "1GiB"}).toServerConfig(c.Ports, false)
	must.NoError(t, err)
	must.Eq(t, int64(256<<20), small.Events.MaxBytes)

	// An explicit limit beyond the storage, a bad prefix and unknown keys
	// are refused.
	_, err = (&BusConfig{MaxStorage: "1GiB", Events: &BusEventsConfig{MaxBytes: "2GiB"}}).toServerConfig(c.Ports, false)
	must.ErrorContains(t, err, "bus.max_storage is 1024MiB")

	// The bucket of the Consul KV: 256MiB, an eighth of a small storage, or
	// what is set; everything the bus keeps must fit into the storage.
	must.Eq(t, int64(256<<20), blocks.bus.ConsulKVMaxBytes)
	must.Eq(t, int64(128<<20), small.ConsulKVMaxBytes)
	kv, err := (&BusConfig{MaxStorage: "1GiB", ConsulKVMaxBytes: "64MiB"}).toServerConfig(c.Ports, false)
	must.NoError(t, err)
	must.Eq(t, int64(64<<20), kv.ConsulKVMaxBytes)
	must.Eq(t, int64((256+64+64+64+288)<<20), kv.PlannedStorage()) // events, usage reports, KV, Rigger logs and bundles (half of what they leave)
	_, err = (&BusConfig{MaxStorage: "1GiB", ConsulKVMaxBytes: "900MiB"}).toServerConfig(c.Ports, false)
	must.ErrorContains(t, err, "Consul KV 900MiB")
	_, err = (&BusConfig{ConsulKVMaxBytes: "lots"}).toServerConfig(c.Ports, false)
	must.ErrorContains(t, err, "consul_kv_max_bytes")
	merged := (&BusConfig{ConsulKVMaxBytes: "1GiB"}).Merge(&BusConfig{ConsulKVMaxBytes: "2GiB"})
	must.Eq(t, "2GiB", merged.ConsulKVMaxBytes)
	_, err = (&BusConfig{Events: &BusEventsConfig{SubjectPrefix: "a..b"}}).toServerConfig(c.Ports, false)
	must.ErrorContains(t, err, "subject_prefix")
	must.NoError(t, os.WriteFile(path, []byte(`server { bus { events { stream = "X" } } }`), 0o600))
	_, err = ParseConfigFile(path)
	must.ErrorContains(t, err, "stream")
}

func TestConfig_Bus_LeafNodes(t *testing.T) {
	ci.Parallel(t)

	// Off by default, on port 4652.
	c := DefaultConfig()
	blocks, err := convertNorcaServerBlocks(c.Server, c.Ports)
	must.NoError(t, err)
	must.False(t, blocks.bus.LeafNodes.Enabled)
	must.Eq(t, bus.DefaultLeafNodePort, blocks.bus.LeafNodes.Port)

	hcl := `
ports {
  bus_leafnode = 7422
}
server {
  enabled = true
  bus {
    leafnodes {
      enabled = true
    }
  }
}`
	path := filepath.Join(t.TempDir(), "bus.hcl")
	must.NoError(t, os.WriteFile(path, []byte(hcl), 0o600))
	parsed, err := ParseConfigFile(path)
	must.NoError(t, err)
	c = DefaultConfig().Merge(parsed)
	blocks, err = convertNorcaServerBlocks(c.Server, c.Ports)
	must.NoError(t, err)
	must.True(t, blocks.bus.LeafNodes.Enabled)
	must.Eq(t, 7422, blocks.bus.LeafNodes.Port)

	// A later file without the block keeps it; one with enabled = false
	// turns it off.
	kept := c.Server.Bus.Merge(&BusConfig{MaxMemory: "64MiB"})
	must.True(t, *kept.LeafNodes.Enabled)
	off := c.Server.Bus.Merge(&BusConfig{LeafNodes: &BusLeafNodesConfig{Enabled: pointer.Of(false)}})
	cfg, err := off.toServerConfig(c.Ports, false)
	must.NoError(t, err)
	must.False(t, cfg.LeafNodes.Enabled)

	// The port must differ from the other bus ports; unknown keys are
	// refused.
	same := c.Ports.Copy()
	same.BusLeafNode = same.Bus
	_, err = c.Server.Bus.toServerConfig(same, false)
	must.ErrorContains(t, err, "bus_leafnode")
	must.NoError(t, os.WriteFile(path, []byte(`server { bus { leafnodes { port = 1 } } }`), 0o600))
	_, err = ParseConfigFile(path)
	must.ErrorContains(t, err, "port")
}

func TestConfig_ClientBus(t *testing.T) {
	ci.Parallel(t)

	// The client uses the bus by default; enabled = false turns it off and
	// a later file can turn it on again.
	var none *ClientBusConfig
	must.True(t, none.IsEnabled())

	path := filepath.Join(t.TempDir(), "client.hcl")
	must.NoError(t, os.WriteFile(path, []byte(`client {
  enabled = true
  bus {
    enabled = false
  }
}`), 0o600))
	parsed, err := ParseConfigFile(path)
	must.NoError(t, err)
	c := DefaultConfig().Merge(parsed)
	must.False(t, c.Client.Bus.IsEnabled())
	must.True(t, c.Client.Bus.Merge(&ClientBusConfig{Enabled: pointer.Of(true)}).IsEnabled())

	must.NoError(t, os.WriteFile(path, []byte(`client { bus { url = "x" } }`), 0o600))
	_, err = ParseConfigFile(path)
	must.ErrorContains(t, err, "url")
}

func TestConfig_ClientUsageAppMetrics(t *testing.T) {
	ci.Parallel(t)

	// Application metrics are read by default, with a 2s timeout.
	var none *ClientUsageConfig
	must.True(t, none.AppMetricsEnabled())
	d, err := none.AppScrapeTimeoutDuration()
	must.NoError(t, err)
	must.Eq(t, 2*time.Second, d)

	path := filepath.Join(t.TempDir(), "client.hcl")
	must.NoError(t, os.WriteFile(path, []byte(`client {
  enabled = true
  usage {
    app_metrics        = false
    app_scrape_timeout = "1s"
  }
}`), 0o600))
	parsed, err := ParseConfigFile(path)
	must.NoError(t, err)
	c := DefaultConfig().Merge(parsed)
	must.False(t, c.Client.Usage.AppMetricsEnabled())
	d, err = c.Client.Usage.AppScrapeTimeoutDuration()
	must.NoError(t, err)
	must.Eq(t, time.Second, d)
	must.True(t, c.Client.Usage.IsEnabled())

	// Merge keeps b's values and a's where b sets none.
	merged := c.Client.Usage.Merge(&ClientUsageConfig{AppMetrics: pointer.Of(true), AppScrapeTimeout: "3s"})
	must.True(t, merged.AppMetricsEnabled())
	d, err = merged.AppScrapeTimeoutDuration()
	must.NoError(t, err)
	must.Eq(t, 3*time.Second, d)
	kept := c.Client.Usage.Merge(&ClientUsageConfig{Enabled: pointer.Of(false)})
	must.False(t, kept.AppMetricsEnabled())
	must.Eq(t, "1s", kept.AppScrapeTimeout)

	// The copy does not share the pointer.
	cp := c.Client.Usage.Copy()
	*cp.AppMetrics = true
	must.False(t, c.Client.Usage.AppMetricsEnabled())

	// A timeout that does not parse, or is not positive, is an error.
	for _, bad := range []string{"soon", "0s", "-1s"} {
		_, err = (&ClientUsageConfig{AppScrapeTimeout: bad}).AppScrapeTimeoutDuration()
		must.Error(t, err)
	}

	// The agent turns the block into the client config.
	conf := DefaultConfig()
	conf.Client.Enabled = true
	conf.Client.Usage = &ClientUsageConfig{AppMetrics: pointer.Of(false), AppScrapeTimeout: "1s"}
	cc, err := (&Agent{config: conf}).clientConfig()
	must.NoError(t, err)
	must.True(t, cc.AppMetricsDisabled)
	must.Eq(t, time.Second, cc.AppScrapeTimeout)

	conf = DefaultConfig()
	conf.Client.Enabled = true
	cc, err = (&Agent{config: conf}).clientConfig()
	must.NoError(t, err)
	must.False(t, cc.AppMetricsDisabled)
	must.Eq(t, 2*time.Second, cc.AppScrapeTimeout)
}

func TestConfig_ClientUsage(t *testing.T) {
	ci.Parallel(t)

	// The client reports usage by default; enabled = false turns it off.
	var none *ClientUsageConfig
	must.True(t, none.IsEnabled())

	path := filepath.Join(t.TempDir(), "client.hcl")
	must.NoError(t, os.WriteFile(path, []byte(`client {
  enabled = true
  usage {
    enabled = false
  }
}`), 0o600))
	parsed, err := ParseConfigFile(path)
	must.NoError(t, err)
	c := DefaultConfig().Merge(parsed)
	must.False(t, c.Client.Usage.IsEnabled())
	must.True(t, c.Client.Usage.Merge(&ClientUsageConfig{Enabled: pointer.Of(true)}).IsEnabled())

	must.NoError(t, os.WriteFile(path, []byte(`client { usage { interval = "5s" } }`), 0o600))
	_, err = ParseConfigFile(path)
	must.ErrorContains(t, err, "interval")
}

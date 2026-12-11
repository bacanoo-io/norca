// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/dustin/go-humanize"
)

// BusConfig is the server's bus block: the system bus, a NATS server with
// JetStream embedded in the servers. It listens on ports.bus (clients) and
// ports.bus_cluster (routes between the servers of a region), with the
// agent's RPC TLS configuration, and on ports.bus_leafnode when leafnodes is
// enabled (leaf nodes of change data capture) or the server has a federation
// block (the links of the federation; without leafnodes enabled the listener
// then refuses the change data capture leaf nodes).
//
//	bus {
//	  enabled         = true
//	  max_memory      = "256MiB"
//	  max_storage     = "4GiB"
//	  max_payload     = "1MiB"
//	  max_connections = 10000
//
//	  consul_kv_max_bytes      = "256MiB"
//	  rigger_logs_max_bytes    = "256MiB"
//	  rigger_logs_max_age      = "720h"
//	  rigger_bundles_max_bytes = "1GiB"
//	  federation_max_bytes     = "1GiB"
//	  reader_compact_threshold = 2000
//
//	  events {
//	    enabled        = true
//	    subject_prefix = "norca"
//	    max_age        = "72h"
//	    max_bytes      = "1GiB"
//	    max_consumers  = 64
//	    topics         = ["*"]
//	  }
//
//	  leafnodes {
//	    enabled = false
//	  }
//	}
type BusConfig struct {
	// Enabled starts the system bus; true by default.
	Enabled *bool `hcl:"enabled"`

	// MaxMemory and MaxStorage bound the JetStream memory and file stores.
	MaxMemory  string `hcl:"max_memory"`
	MaxStorage string `hcl:"max_storage"`

	// MaxPayload bounds the size of a message.
	MaxPayload string `hcl:"max_payload"`

	// ConsulKVMaxBytes bounds the bucket of the Consul KV of the compat API
	// on the bus; a write beyond it fails. Default 256MiB, or an eighth of
	// max_storage when that is less.
	ConsulKVMaxBytes string `hcl:"consul_kv_max_bytes"`

	// RiggerLogsMaxBytes and RiggerLogsMaxAge bound the stream of the logs
	// of the stack operations of Rigger; the oldest logs go first. Default
	// 256MiB (or a sixteenth of max_storage when that is less) and 720h.
	RiggerLogsMaxBytes string `hcl:"rigger_logs_max_bytes"`
	RiggerLogsMaxAge   string `hcl:"rigger_logs_max_age"`

	// RiggerBundlesMaxBytes bounds the object store of the bundles of Rigger
	// imported into the cluster; an import beyond it fails. Default 1GiB, or
	// half of what the other streams leave of max_storage when that is less.
	RiggerBundlesMaxBytes string `hcl:"rigger_bundles_max_bytes"`

	// FederationMaxBytes bounds the storage of the account FEDERATION of the
	// regions of a federation; it counts in the storage plan only with a
	// federation block. NATS counts an account limit once for every replica
	// of every stream, so in a region of three servers the streams hold about
	// a third of it as data; the storage plan books the whole limit on every
	// server, which over-books and is safe. Default 1GiB.
	FederationMaxBytes string `hcl:"federation_max_bytes"`

	// MaxConnections bounds the client connections of a server.
	MaxConnections int `hcl:"max_connections"`

	// ReaderCompactThreshold is how many retired reader accounts of change
	// data capture a server has at least before it drops them, which closes
	// every client connection of that server once. Default 2000.
	ReaderCompactThreshold int `hcl:"reader_compact_threshold"`

	// Events configures the event stream the leader publishes.
	Events *BusEventsConfig `hcl:"events"`

	// LeafNodes configures the listener of the leaf nodes.
	LeafNodes *BusLeafNodesConfig `hcl:"leafnodes"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// BusEventsConfig is the events block of the bus: the leader publishes the
// events of the region into the stream NORCA_EVENTS_<region>.
type BusEventsConfig struct {
	Enabled       *bool    `hcl:"enabled"`
	SubjectPrefix string   `hcl:"subject_prefix"`
	MaxAge        string   `hcl:"max_age"`
	MaxBytes      string   `hcl:"max_bytes"`
	MaxConsumers  int      `hcl:"max_consumers"`
	Topics        []string `hcl:"topics"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// BusLeafNodesConfig is the leafnodes block of the bus: NATS servers outside
// the cluster attach as leaf nodes with an ACL token whose cdc rule allows a
// leaf, and read the change streams one way (change data capture).
type BusLeafNodesConfig struct {
	Enabled *bool `hcl:"enabled"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

func (l *BusLeafNodesConfig) Copy() *BusLeafNodesConfig {
	if l == nil {
		return nil
	}
	nl := *l
	nl.Enabled = pointer.Copy(l.Enabled)
	nl.ExtraKeysHCL = slices.Clone(l.ExtraKeysHCL)
	return &nl
}

// Merge merges b into a copy of a.
func (a *BusLeafNodesConfig) Merge(b *BusLeafNodesConfig) *BusLeafNodesConfig {
	if a == nil {
		return b.Copy()
	}
	result := a.Copy()
	if b != nil && b.Enabled != nil {
		result.Enabled = pointer.Copy(b.Enabled)
	}
	return result
}

func (e *BusEventsConfig) Copy() *BusEventsConfig {
	if e == nil {
		return nil
	}
	ne := *e
	ne.Enabled = pointer.Copy(e.Enabled)
	ne.Topics = slices.Clone(e.Topics)
	ne.ExtraKeysHCL = slices.Clone(e.ExtraKeysHCL)
	return &ne
}

// Merge merges b into a copy of a.
func (a *BusEventsConfig) Merge(b *BusEventsConfig) *BusEventsConfig {
	if a == nil {
		return b.Copy()
	}
	result := a.Copy()
	if b == nil {
		return result
	}
	if b.Enabled != nil {
		result.Enabled = pointer.Copy(b.Enabled)
	}
	if b.SubjectPrefix != "" {
		result.SubjectPrefix = b.SubjectPrefix
	}
	if b.MaxAge != "" {
		result.MaxAge = b.MaxAge
	}
	if b.MaxBytes != "" {
		result.MaxBytes = b.MaxBytes
	}
	if b.MaxConsumers != 0 {
		result.MaxConsumers = b.MaxConsumers
	}
	if b.Topics != nil {
		result.Topics = slices.Clone(b.Topics)
	}
	return result
}

// extraKeys checks the events and leafnodes blocks, which UnusedKeys does
// not descend into.
func (b *BusConfig) extraKeys() error {
	if b == nil {
		return nil
	}
	if b.Events != nil {
		helper.RemoveEqualFold(&b.ExtraKeysHCL, "events")
		if err := helper.UnusedKeys(b.Events); err != nil {
			return fmt.Errorf("server.bus.events: %w", err)
		}
	}
	if b.LeafNodes != nil {
		helper.RemoveEqualFold(&b.ExtraKeysHCL, "leafnodes")
		if err := helper.UnusedKeys(b.LeafNodes); err != nil {
			return fmt.Errorf("server.bus.leafnodes: %w", err)
		}
	}
	return nil
}

func (b *BusConfig) Copy() *BusConfig {
	if b == nil {
		return nil
	}
	nb := *b
	nb.Enabled = pointer.Copy(b.Enabled)
	nb.Events = b.Events.Copy()
	nb.LeafNodes = b.LeafNodes.Copy()
	nb.ExtraKeysHCL = slices.Clone(b.ExtraKeysHCL)
	return &nb
}

// Merge merges b into a copy of a.
func (a *BusConfig) Merge(b *BusConfig) *BusConfig {
	if a == nil {
		return b.Copy()
	}
	result := a.Copy()
	if b == nil {
		return result
	}
	if b.Enabled != nil {
		result.Enabled = pointer.Copy(b.Enabled)
	}
	if b.MaxMemory != "" {
		result.MaxMemory = b.MaxMemory
	}
	if b.MaxStorage != "" {
		result.MaxStorage = b.MaxStorage
	}
	if b.MaxPayload != "" {
		result.MaxPayload = b.MaxPayload
	}
	if b.ConsulKVMaxBytes != "" {
		result.ConsulKVMaxBytes = b.ConsulKVMaxBytes
	}
	if b.RiggerLogsMaxBytes != "" {
		result.RiggerLogsMaxBytes = b.RiggerLogsMaxBytes
	}
	if b.RiggerLogsMaxAge != "" {
		result.RiggerLogsMaxAge = b.RiggerLogsMaxAge
	}
	if b.RiggerBundlesMaxBytes != "" {
		result.RiggerBundlesMaxBytes = b.RiggerBundlesMaxBytes
	}
	if b.FederationMaxBytes != "" {
		result.FederationMaxBytes = b.FederationMaxBytes
	}
	if b.MaxConnections != 0 {
		result.MaxConnections = b.MaxConnections
	}
	if b.ReaderCompactThreshold != 0 {
		result.ReaderCompactThreshold = b.ReaderCompactThreshold
	}
	if b.Events != nil {
		result.Events = result.Events.Merge(b.Events)
	}
	if b.LeafNodes != nil {
		result.LeafNodes = result.LeafNodes.Merge(b.LeafNodes)
	}
	return result
}

// toServerConfig converts the agent configuration into the server's bus
// configuration, applying defaults and validating it. The ports come from
// the agent's ports block. federation is whether the server has a federation
// block: the account FEDERATION then counts in the storage plan.
func (b *BusConfig) toServerConfig(ports *Ports, federation bool) (*bus.Config, error) {
	cfg := bus.DefaultConfig()
	cfg.Enabled = true
	cfg.Federation = federation
	if ports != nil {
		if ports.Bus != 0 {
			cfg.Port = ports.Bus
		}
		if ports.BusCluster != 0 {
			cfg.ClusterPort = ports.BusCluster
		}
		if ports.BusLeafNode != 0 {
			cfg.LeafNodes.Port = ports.BusLeafNode
		}
	}
	if b == nil {
		b = &BusConfig{}
	}

	if b.Enabled != nil {
		cfg.Enabled = *b.Enabled
	}
	if b.LeafNodes != nil && b.LeafNodes.Enabled != nil {
		cfg.LeafNodes.Enabled = *b.LeafNodes.Enabled
	}
	sizes := []struct {
		name  string
		value string
		field *int64
	}{
		{"max_memory", b.MaxMemory, &cfg.MaxMemory},
		{"max_storage", b.MaxStorage, &cfg.MaxStorage},
	}
	for _, s := range sizes {
		if s.value == "" {
			continue
		}
		v, err := humanize.ParseBytes(s.value)
		if err != nil || v > math.MaxInt64 {
			return nil, fmt.Errorf("bus.%s can't parse size %s", s.name, s.value)
		}
		*s.field = int64(v)
	}
	if b.MaxPayload != "" {
		v, err := humanize.ParseBytes(b.MaxPayload)
		if err != nil || v > 64<<20 {
			return nil, fmt.Errorf("bus.max_payload must be a size up to 64MiB, not %s", b.MaxPayload)
		}
		cfg.MaxPayload = int32(v)
	}
	if b.MaxConnections != 0 {
		cfg.MaxConnections = b.MaxConnections
	}
	if b.ReaderCompactThreshold != 0 {
		cfg.ReaderCompactThreshold = b.ReaderCompactThreshold
	}

	// The bucket of the Consul KV takes at most an eighth of the storage
	// unless its limit is set.
	cfg.ConsulKVMaxBytes = min(cfg.ConsulKVMaxBytes, cfg.MaxStorage/8)
	if b.ConsulKVMaxBytes != "" {
		v, err := humanize.ParseBytes(b.ConsulKVMaxBytes)
		if err != nil || v > math.MaxInt64 {
			return nil, fmt.Errorf("bus.consul_kv_max_bytes can't parse size %s", b.ConsulKVMaxBytes)
		}
		cfg.ConsulKVMaxBytes = int64(v)
	}

	// The logs of the operations of Rigger take at most a sixteenth of the
	// storage unless their limit is set (bus.Config.RiggerLogsBytes).
	if b.RiggerLogsMaxBytes != "" {
		v, err := humanize.ParseBytes(b.RiggerLogsMaxBytes)
		if err != nil || v > math.MaxInt64 {
			return nil, fmt.Errorf("bus.rigger_logs_max_bytes can't parse size %s", b.RiggerLogsMaxBytes)
		}
		cfg.RiggerLogsMaxBytes = int64(v)
	}
	if b.RiggerBundlesMaxBytes != "" {
		v, err := humanize.ParseBytes(b.RiggerBundlesMaxBytes)
		if err != nil || v > math.MaxInt64 {
			return nil, fmt.Errorf("bus.rigger_bundles_max_bytes can't parse size %s", b.RiggerBundlesMaxBytes)
		}
		cfg.RiggerBundlesMaxBytes = int64(v)
	}
	if b.FederationMaxBytes != "" {
		v, err := humanize.ParseBytes(b.FederationMaxBytes)
		if err != nil || v > math.MaxInt64 {
			return nil, fmt.Errorf("bus.federation_max_bytes can't parse size %s", b.FederationMaxBytes)
		}
		cfg.FederationMaxBytes = int64(v)
	}
	if b.RiggerLogsMaxAge != "" {
		d, err := time.ParseDuration(b.RiggerLogsMaxAge)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("bus.rigger_logs_max_age must be a positive duration, not %s", b.RiggerLogsMaxAge)
		}
		cfg.RiggerLogsMaxAge = d
	}

	// The event stream takes at most a quarter of the storage unless its
	// limit is set.
	cfg.Events.MaxBytes = min(cfg.Events.MaxBytes, cfg.MaxStorage/4)
	if e := b.Events; e != nil {
		if e.Enabled != nil {
			cfg.Events.Enabled = *e.Enabled
		}
		if e.SubjectPrefix != "" {
			cfg.Events.SubjectPrefix = e.SubjectPrefix
		}
		if e.MaxAge != "" {
			d, err := time.ParseDuration(e.MaxAge)
			if err != nil {
				return nil, fmt.Errorf("bus.events.max_age can't parse time duration %s", e.MaxAge)
			}
			cfg.Events.MaxAge = d
		}
		if e.MaxBytes != "" {
			v, err := humanize.ParseBytes(e.MaxBytes)
			if err != nil || v > math.MaxInt64 {
				return nil, fmt.Errorf("bus.events.max_bytes can't parse size %s", e.MaxBytes)
			}
			cfg.Events.MaxBytes = int64(v)
		}
		if e.MaxConsumers != 0 {
			cfg.Events.MaxConsumers = e.MaxConsumers
		}
		if e.Topics != nil {
			cfg.Events.Topics = slices.Clone(e.Topics)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ClientUsageConfig is the client's usage block: whether the client reports
// the usage of its task groups (for the built-in autoscaler and the metrics
// store of the servers) when the servers ask for it.
//
//	usage {
//	  enabled            = true
//	  app_metrics        = true
//	  app_scrape_timeout = "2s"
//	}
//
// app_metrics turns the reads of the metrics endpoints of the allocations on
// or off; app_scrape_timeout bounds one read.
type ClientUsageConfig struct {
	Enabled          *bool  `hcl:"enabled"`
	AppMetrics       *bool  `hcl:"app_metrics"`
	AppScrapeTimeout string `hcl:"app_scrape_timeout"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// defaultAppScrapeTimeout is the read timeout when none is configured.
const defaultAppScrapeTimeout = 2 * time.Second

// IsEnabled reports whether the client reports usage; true by default.
func (c *ClientUsageConfig) IsEnabled() bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}

// AppMetricsEnabled reports whether the client reads the metrics endpoints of
// its allocations; true by default.
func (c *ClientUsageConfig) AppMetricsEnabled() bool {
	return c == nil || c.AppMetrics == nil || *c.AppMetrics
}

// AppScrapeTimeoutDuration returns the timeout of one read: two seconds when
// none is set, an error when it does not parse or is not positive.
func (c *ClientUsageConfig) AppScrapeTimeoutDuration() (time.Duration, error) {
	if c == nil || c.AppScrapeTimeout == "" {
		return defaultAppScrapeTimeout, nil
	}
	d, err := time.ParseDuration(c.AppScrapeTimeout)
	if err != nil {
		return 0, fmt.Errorf("client.usage.app_scrape_timeout can't parse duration %q: %w", c.AppScrapeTimeout, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("client.usage.app_scrape_timeout must be positive, got %q", c.AppScrapeTimeout)
	}
	return d, nil
}

func (c *ClientUsageConfig) Copy() *ClientUsageConfig {
	if c == nil {
		return nil
	}
	nc := *c
	nc.Enabled = pointer.Copy(c.Enabled)
	nc.AppMetrics = pointer.Copy(c.AppMetrics)
	nc.ExtraKeysHCL = slices.Clone(c.ExtraKeysHCL)
	return &nc
}

// Merge merges b into a copy of a.
func (a *ClientUsageConfig) Merge(b *ClientUsageConfig) *ClientUsageConfig {
	if a == nil {
		return b.Copy()
	}
	result := a.Copy()
	if b != nil && b.Enabled != nil {
		result.Enabled = pointer.Copy(b.Enabled)
	}
	if b != nil && b.AppMetrics != nil {
		result.AppMetrics = pointer.Copy(b.AppMetrics)
	}
	if b != nil && b.AppScrapeTimeout != "" {
		result.AppScrapeTimeout = b.AppScrapeTimeout
	}
	return result
}

// ClientBusConfig is the client's bus block: whether the client connects to
// the system bus of the servers (with its node secret) for the features
// that use it, such as the Consul KV of consul_compat.
//
//	bus {
//	  enabled = true
//	}
type ClientBusConfig struct {
	Enabled *bool `hcl:"enabled"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// IsEnabled reports whether the client uses the bus; true by default.
func (c *ClientBusConfig) IsEnabled() bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}

func (c *ClientBusConfig) Copy() *ClientBusConfig {
	if c == nil {
		return nil
	}
	nc := *c
	nc.Enabled = pointer.Copy(c.Enabled)
	nc.ExtraKeysHCL = slices.Clone(c.ExtraKeysHCL)
	return &nc
}

// Merge merges b into a copy of a.
func (a *ClientBusConfig) Merge(b *ClientBusConfig) *ClientBusConfig {
	if a == nil {
		return b.Copy()
	}
	result := a.Copy()
	if b != nil && b.Enabled != nil {
		result.Enabled = pointer.Copy(b.Enabled)
	}
	return result
}

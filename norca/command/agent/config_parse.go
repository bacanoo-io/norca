// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	client "github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/hashicorp/hcl"
)

// ParseConfigFile returns an agent.Config from parsed from a file.
func ParseConfigFile(path string) (*Config, error) {
	// slurp
	var buf bytes.Buffer
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := io.Copy(&buf, f); err != nil {
		return nil, err
	}

	// parse
	c := &Config{
		Client: &ClientConfig{
			ServerJoin: &ServerJoin{},
			TemplateConfig: &client.ClientTemplateConfig{
				Wait:        &client.WaitConfig{},
				WaitBounds:  &client.WaitConfig{},
				ConsulRetry: &client.RetryConfig{},
				VaultRetry:  &client.RetryConfig{},
				NomadRetry:  &client.RetryConfig{},
			},
		},
		Server: &ServerConfig{
			PlanRejectionTracker: &PlanRejectionTracker{},
			ServerJoin:           &ServerJoin{},
		},
		ACL:       &ACLConfig{},
		Consul:    &config.ConsulConfig{},
		Autopilot: &config.AutopilotConfig{},
		Telemetry: &Telemetry{},
		Vault:     &config.VaultConfig{},
	}

	err = hcl.Decode(c, buf.String())
	if err != nil {
		return nil, fmt.Errorf("failed to decode HCL file %s: %w", path, err)
	}

	// convert strings to time.Durations
	tds := []durationConversionMap{
		{"gc_interval", &c.Client.GCInterval, &c.Client.GCIntervalHCL, nil},
		{"acl.token_ttl", &c.ACL.TokenTTL, &c.ACL.TokenTTLHCL, nil},
		{"acl.policy_ttl", &c.ACL.PolicyTTL, &c.ACL.PolicyTTLHCL, nil},
		{"acl.policy_ttl", &c.ACL.RoleTTL, &c.ACL.RoleTTLHCL, nil},
		{"acl.token_min_expiration_ttl", &c.ACL.TokenMinExpirationTTL, &c.ACL.TokenMinExpirationTTLHCL, nil},
		{"acl.token_max_expiration_ttl", &c.ACL.TokenMaxExpirationTTL, &c.ACL.TokenMaxExpirationTTLHCL, nil},
		{"client.server_join.retry_interval", &c.Client.ServerJoin.RetryInterval, &c.Client.ServerJoin.RetryIntervalHCL, nil},
		{"server.heartbeat_grace", &c.Server.HeartbeatGrace, &c.Server.HeartbeatGraceHCL, nil},
		{"server.min_heartbeat_ttl", &c.Server.MinHeartbeatTTL, &c.Server.MinHeartbeatTTLHCL, nil},
		{"server.failover_heartbeat_ttl", &c.Server.FailoverHeartbeatTTL, &c.Server.FailoverHeartbeatTTLHCL, nil},
		{"server.plan_rejection_tracker.node_window", &c.Server.PlanRejectionTracker.NodeWindow, &c.Server.PlanRejectionTracker.NodeWindowHCL, nil},
		{"server.retry_interval", &c.Server.RetryInterval, &c.Server.RetryIntervalHCL, nil},
		{"server.worker_shutdown_timeout", nil, &c.Server.WorkerShutdownTimeoutHCL,
			func(d *time.Duration) {
				c.Server.WorkerShutdownTimeout = d
			},
		},
		{"server.server_join.retry_interval", &c.Server.ServerJoin.RetryInterval, &c.Server.ServerJoin.RetryIntervalHCL, nil},
		{"consul.timeout", nil, &c.Consul.TimeoutHCL,
			func(d *time.Duration) {
				c.Consul.Timeout = d
			},
		},
		{"autopilot.server_stabilization_time", nil, &c.Autopilot.ServerStabilizationTimeHCL,
			func(d *time.Duration) {
				c.Autopilot.ServerStabilizationTime = d
			},
		},
		{"autopilot.last_contact_threshold", nil, &c.Autopilot.LastContactThresholdHCL,
			func(d *time.Duration) {
				c.Autopilot.LastContactThreshold = d
			},
		},
		{"autopilot.standby_failover_after", nil, &c.Autopilot.StandbyFailoverAfterHCL,
			func(d *time.Duration) {
				c.Autopilot.StandbyFailoverAfter = d
			},
		},
		{"autopilot.standby_cooldown", nil, &c.Autopilot.StandbyCooldownHCL,
			func(d *time.Duration) {
				c.Autopilot.StandbyCooldown = d
			},
		},
		{"telemetry.collection_interval", &c.Telemetry.collectionInterval, &c.Telemetry.CollectionInterval, nil},
		{"client.template.block_query_wait", nil, &c.Client.TemplateConfig.BlockQueryWaitTimeHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.BlockQueryWaitTime = d
			},
		},
		{"client.template.max_stale", nil, &c.Client.TemplateConfig.MaxStaleHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.MaxStale = d
			}},
		{"client.template.wait.min", nil, &c.Client.TemplateConfig.Wait.MinHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.Wait.Min = d
			},
		},
		{"client.template.wait.max", nil, &c.Client.TemplateConfig.Wait.MaxHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.Wait.Max = d
			},
		},
		{"client.template.wait_bounds.min", nil, &c.Client.TemplateConfig.WaitBounds.MinHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.WaitBounds.Min = d
			},
		},
		{"client.template.wait_bounds.max", nil, &c.Client.TemplateConfig.WaitBounds.MaxHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.WaitBounds.Max = d
			},
		},
		{"client.template.consul_retry.backoff", nil, &c.Client.TemplateConfig.ConsulRetry.BackoffHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.ConsulRetry.Backoff = d
			},
		},
		{"client.template.consul_retry.max_backoff", nil, &c.Client.TemplateConfig.ConsulRetry.MaxBackoffHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.ConsulRetry.MaxBackoff = d
			},
		},
		{"client.template.vault_retry.backoff", nil, &c.Client.TemplateConfig.VaultRetry.BackoffHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.VaultRetry.Backoff = d
			},
		},
		{"client.template.vault_retry.max_backoff", nil, &c.Client.TemplateConfig.VaultRetry.MaxBackoffHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.VaultRetry.MaxBackoff = d
			},
		},
		{"client.template.nomad_retry.backoff", nil, &c.Client.TemplateConfig.NomadRetry.BackoffHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.NomadRetry.Backoff = d
			},
		},
		{"client.template.nomad_retry.max_backoff", nil, &c.Client.TemplateConfig.NomadRetry.MaxBackoffHCL,
			func(d *time.Duration) {
				c.Client.TemplateConfig.NomadRetry.MaxBackoff = d
			},
		},
	}

	// Add admission webhooks for time.Duration parsing
	if c.Server.Admission != nil {
		for _, w := range c.Server.Admission.Webhooks {
			tds = append(tds, durationConversionMap{
				fmt.Sprintf("server.admission.webhook.%s.timeout", w.Name), &w.Timeout, &w.TimeoutHCL, nil})
		}
	}

	// convert strings to time.Durations
	err = convertDurations(tds)
	if err != nil {
		return nil, err
	}
	if _, err := c.Telemetry.Prometheus.ExpirationDuration(); err != nil {
		return nil, err
	}

	// report unexpected keys
	err = extraKeys(c)
	if err != nil {
		return nil, err
	}

	// Set client template config or its members to nil if not set.
	finalizeClientTemplateConfig(c)

	return c, nil
}

// durationConversionMap holds args for one duration conversion
type durationConversionMap struct {
	targetFieldPath string
	targetField     *time.Duration
	sourceField     *string
	setFunc         func(*time.Duration)
}

// convertDurations parses the duration strings specified in the config files
// into time.Durations
func convertDurations(xs []durationConversionMap) error {
	for _, x := range xs {
		// if targetField is not a pointer itself, use the field map.
		if x.targetField != nil && x.sourceField != nil && "" != *x.sourceField {
			d, err := time.ParseDuration(*x.sourceField)
			if err != nil {
				return fmt.Errorf("%s can't parse time duration %s", x.targetFieldPath, *x.sourceField)
			}

			*x.targetField = d
		} else if x.setFunc != nil && x.sourceField != nil && "" != *x.sourceField {
			// if targetField is a pointer itself, use the setFunc closure.
			d, err := time.ParseDuration(*x.sourceField)
			if err != nil {
				return fmt.Errorf("%s can't parse time duration %s", x.targetFieldPath, *x.sourceField)
			}
			x.setFunc(&d)
		}
	}

	return nil
}

// errAuthoritativeRegion refuses the authoritative_region of a server: every
// region is on its own.
var errAuthoritativeRegion = errors.New("authoritative_region is no longer supported: " +
	"every region is on its own; configure the regions with one GitOps repository and " +
	"regions/<region>.vars.hcl")

// namesAuthoritativeRegion reports whether the unexpected keys hold
// authoritative_region.
func namesAuthoritativeRegion(keys []string) bool {
	return slices.ContainsFunc(keys, func(k string) bool {
		return strings.EqualFold(k, "authoritative_region")
	})
}

// removeConfigKeys removes the key of a block and the keys of the blocks in it
// from the unexpected keys.
func removeConfigKeys(keys *[]string, key string, block map[string]any) {
	helper.RemoveEqualFold(keys, key)
	for k, v := range block {
		blocks, _ := v.([]map[string]any)
		for _, b := range blocks {
			removeConfigKeys(keys, k, b)
		}
	}
}

func extraKeys(c *Config) error {
	// A server with an authoritative region is refused with the way to
	// configure the regions, not as an unknown key.
	if namesAuthoritativeRegion(c.Server.ExtraKeysHCL) || namesAuthoritativeRegion(c.ExtraKeysHCL) {
		return errAuthoritativeRegion
	}

	// hcl leaves behind extra keys when parsing JSON. These keys
	// are kept on the top level, taken from slices or the keys of
	// structs contained in slices. Clean up before looking for
	// extra keys.
	for range c.HTTPAPIResponseHeaders {
		helper.RemoveEqualFold(&c.ExtraKeysHCL, "http_api_response_headers")
	}

	for _, p := range c.Plugins {
		helper.RemoveEqualFold(&c.ExtraKeysHCL, p.Name)
		helper.RemoveEqualFold(&c.ExtraKeysHCL, "config")
		helper.RemoveEqualFold(&c.ExtraKeysHCL, "plugin")
		// UnusedKeys doesn't descend into slices, check the blocks here. The
		// plugin itself checks its config, whose blocks are left behind in
		// JSON.
		removeConfigKeys(&p.ExtraKeysHCL, "config", p.Config)
		if err := helper.UnusedKeys(p); err != nil {
			return fmt.Errorf("plugin.%s: %w", p.Name, err)
		}
	}

	for _, k := range []string{"options", "meta", "chroot_env", "servers", "server_join"} {
		helper.RemoveEqualFold(&c.ExtraKeysHCL, k)
		helper.RemoveEqualFold(&c.ExtraKeysHCL, "client")
	}

	// stats is an unused key, continue to silently ignore it
	helper.RemoveEqualFold(&c.Client.ExtraKeysHCL, "stats")

	// Remove HostVolume extra keys
	for _, hv := range c.Client.HostVolumes {
		helper.RemoveEqualFold(&c.Client.ExtraKeysHCL, hv.Name)
		helper.RemoveEqualFold(&c.Client.ExtraKeysHCL, "host_volume")
	}

	// Remove HostNetwork extra keys
	for _, hn := range c.Client.HostNetworks {
		helper.RemoveEqualFold(&c.Client.ExtraKeysHCL, hn.Name)
		helper.RemoveEqualFold(&c.Client.ExtraKeysHCL, "host_network")
	}

	// Remove the key of the repeated route blocks of the client's secrets
	// block (Norca)
	if c.Client.Secrets != nil {
		for _, r := range c.Client.Secrets.Routes {
			helper.RemoveEqualFold(&c.Client.Secrets.ExtraKeysHCL, r.Prefix)
			helper.RemoveEqualFold(&c.Client.Secrets.ExtraKeysHCL, "route")
			// UnusedKeys doesn't descend into slices, check the blocks here
			if err := helper.UnusedKeys(r); err != nil {
				return fmt.Errorf("client.secrets.route.%s: %w", r.Prefix, err)
			}
		}
		for _, r := range c.Client.Secrets.VaultKV {
			helper.RemoveEqualFold(&c.Client.Secrets.ExtraKeysHCL, r.Prefix)
			helper.RemoveEqualFold(&c.Client.Secrets.ExtraKeysHCL, "vault_kv")
			if err := helper.UnusedKeys(r); err != nil {
				return fmt.Errorf("client.secrets.vault_kv.%s: %w", r.Prefix, err)
			}
		}
	}

	for _, k := range []string{"enabled_schedulers", "start_join", "retry_join", "server_join"} {
		helper.RemoveEqualFold(&c.ExtraKeysHCL, k)
		helper.RemoveEqualFold(&c.ExtraKeysHCL, "server")
	}

	for _, k := range []string{"preemption_config"} {
		helper.RemoveEqualFold(&c.Server.ExtraKeysHCL, k)
	}

	// Remove the labels of the autoscaler apm and strategy blocks
	if c.Server.Autoscaler != nil {
		for _, p := range c.Server.Autoscaler.APMs {
			helper.RemoveEqualFold(&c.Server.Autoscaler.ExtraKeysHCL, p.Name)
			helper.RemoveEqualFold(&c.Server.Autoscaler.ExtraKeysHCL, "apm")
			helper.RemoveEqualFold(&p.ExtraKeysHCL, "config")
			if err := helper.UnusedKeys(p); err != nil {
				return fmt.Errorf("server.autoscaler.apm.%s: %w", p.Name, err)
			}
		}
		for _, p := range c.Server.Autoscaler.Strategies {
			helper.RemoveEqualFold(&c.Server.Autoscaler.ExtraKeysHCL, p.Name)
			helper.RemoveEqualFold(&c.Server.Autoscaler.ExtraKeysHCL, "strategy")
			helper.RemoveEqualFold(&p.ExtraKeysHCL, "config")
			if err := helper.UnusedKeys(p); err != nil {
				return fmt.Errorf("server.autoscaler.strategy.%s: %w", p.Name, err)
			}
		}
		if ns := c.Server.Autoscaler.NodeScaling; ns != nil {
			helper.RemoveEqualFold(&c.Server.Autoscaler.ExtraKeysHCL, "node_scaling")
			for _, p := range ns.Pools {
				helper.RemoveEqualFold(&ns.ExtraKeysHCL, p.Name)
				helper.RemoveEqualFold(&ns.ExtraKeysHCL, "pool")
				if err := helper.UnusedKeys(p); err != nil {
					return fmt.Errorf("server.autoscaler.node_scaling.pool.%s: %w", p.Name, err)
				}
			}
		}
	}

	// Remove the labels of the backup destination blocks
	if err := c.Server.Backup.extraKeys(); err != nil {
		return err
	}

	// Check the events block of the bus
	if err := c.Server.Bus.extraKeys(); err != nil {
		return err
	}

	// Remove the labels of the keyring seal blocks
	if c.Server.Keyring != nil {
		for _, seal := range c.Server.Keyring.Seals {
			helper.RemoveEqualFold(&c.Server.Keyring.ExtraKeysHCL, seal.Type)
			helper.RemoveEqualFold(&c.Server.Keyring.ExtraKeysHCL, "seal")
			if err := helper.UnusedKeys(seal); err != nil {
				return fmt.Errorf("server.keyring.seal.%s: %w", seal.Type, err)
			}
		}
	}

	// Remove admission webhook extra keys
	if c.Server.Admission != nil {
		for _, w := range c.Server.Admission.Webhooks {
			helper.RemoveEqualFold(&c.Server.Admission.ExtraKeysHCL, w.Name)
			helper.RemoveEqualFold(&c.Server.Admission.ExtraKeysHCL, "webhook")

			// UnusedKeys doesn't descend into slices, check webhooks here
			if err := helper.UnusedKeys(w); err != nil {
				return fmt.Errorf("server.admission.webhook.%s: %w", w.Name, err)
			}
		}
	}

	// The list of the telemetry block leaves its keys behind in JSON
	for _, k := range []string{"prefix_filter"} {
		helper.RemoveEqualFold(&c.ExtraKeysHCL, k)
		helper.RemoveEqualFold(&c.ExtraKeysHCL, "telemetry")
	}
	c.Telemetry.removeJSONKeys(&c.ExtraKeysHCL)

	return helper.UnusedKeys(c)
}

// hcl.Decode will error if the ClientTemplateConfig isn't initialized with empty
// structs, however downstream code expect nils if the struct only contains fields
// with the zero value for its type. This function nils out type members that are
// structs where all the member fields are just the zero value for its type.
func finalizeClientTemplateConfig(config *Config) {
	if config.Client.TemplateConfig.Wait.IsEmpty() {
		config.Client.TemplateConfig.Wait = nil
	}

	if config.Client.TemplateConfig.WaitBounds.IsEmpty() {
		config.Client.TemplateConfig.WaitBounds = nil
	}

	if config.Client.TemplateConfig.ConsulRetry.IsEmpty() {
		config.Client.TemplateConfig.ConsulRetry = nil
	}

	if config.Client.TemplateConfig.VaultRetry.IsEmpty() {
		config.Client.TemplateConfig.VaultRetry = nil
	}

	if config.Client.TemplateConfig.NomadRetry.IsEmpty() {
		config.Client.TemplateConfig.NomadRetry = nil
	}

	if config.Client.TemplateConfig.IsEmpty() {
		config.Client.TemplateConfig = nil
	}
}

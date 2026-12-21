// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"fmt"
	"slices"
	"time"

	clientconfig "github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/telemetry"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/secretstore"
	"github.com/bacanoo-io/norca/rigger/fetch"
)

// norcaServerBlocks are the Norca blocks of the server configuration,
// converted and validated.
type norcaServerBlocks struct {
	admission    *config.AdmissionConfig
	keyring      *config.KeyringConfig
	mtls         *config.MTLSConfig
	autoscaler   *autoscaler.Config
	backup       *backup.Config
	bus          *bus.Config
	metricsStore *metricsstore.Config
	rebalancer   *rebalancer.Config
	secretsAudit *secretstore.AuditFileConfig

	// riggerFetchLimits are the limits of the rigger block; a limit of 0
	// keeps the server default.
	riggerFetchLimits fetch.Limits
	// riggerEvaluationSteps bounds the steps of an evaluation; 0 keeps the
	// default.
	riggerEvaluationSteps int
	// riggerProcessLimits bound the process of the evaluations; a limit of
	// 0 keeps the default.
	riggerProcessLimits norca.RiggerProcessLimits

	// secretsExpiryWarning is the expiry warning window of the secrets
	// watcher; 0 keeps the server default.
	secretsExpiryWarning time.Duration

	// secretsOperatorTimeout bounds the calls to the operators of secret
	// engines.
	secretsOperatorTimeout time.Duration

	// discoveryOverflowFraction is the default overflow fraction of the
	// native_service_discovery block; nil keeps the server default.
	discoveryOverflowFraction *float64
}

// convertNorcaServerBlocks converts and validates the Norca blocks of the
// server configuration: admission, keyring, mtls, autoscaler, backup, bus,
// metrics_store, rigger, secrets and native_service_discovery. The agent runs
// it when it starts the server and config validate runs it on the files, so
// both report the same errors.
func convertNorcaServerBlocks(s *ServerConfig, ports *Ports) (*norcaServerBlocks, error) {
	out := &norcaServerBlocks{}
	if s == nil {
		s = &ServerConfig{}
	}

	if admissionConf := s.Admission.Copy(); admissionConf != nil {
		admissionConf.Canonicalize()
		if err := admissionConf.Validate(); err != nil {
			return nil, fmt.Errorf("invalid server admission configuration: %w", err)
		}
		out.admission = admissionConf
	}

	if keyringConf := s.Keyring.Copy(); keyringConf != nil {
		if err := keyringConf.Validate(); err != nil {
			return nil, fmt.Errorf("invalid server keyring configuration: %w", err)
		}
		out.keyring = keyringConf
	}

	if mtlsConf := s.MTLS.Copy(); mtlsConf != nil {
		if err := mtlsConf.Finalize(); err != nil {
			return nil, fmt.Errorf("invalid server mtls configuration: %w", err)
		}
		if mtlsConf.TrustDomain != "" {
			if err := structs.ValidateSPIFFETrustDomain(mtlsConf.TrustDomain); err != nil {
				return nil, fmt.Errorf("invalid server mtls configuration: %w", err)
			}
		}
		out.mtls = mtlsConf
	}

	if err := s.NativeServiceDiscovery.Validate(); err != nil {
		return nil, fmt.Errorf("invalid server native_service_discovery configuration: %w", err)
	}
	if s.NativeServiceDiscovery != nil {
		out.discoveryOverflowFraction = s.NativeServiceDiscovery.DefaultOverflowFraction
	}

	var err error
	if out.autoscaler, err = s.Autoscaler.toServerConfig(); err != nil {
		return nil, err
	}
	if out.backup, err = s.Backup.toServerConfig(); err != nil {
		return nil, err
	}
	if out.bus, err = s.Bus.toServerConfig(ports); err != nil {
		return nil, fmt.Errorf("invalid server bus configuration: %w", err)
	}
	if out.metricsStore, err = s.MetricsStore.toServerConfig(); err != nil {
		return nil, fmt.Errorf("invalid server metrics_store configuration: %w", err)
	}
	if out.rebalancer, err = s.Rebalancer.toServerConfig(); err != nil {
		return nil, fmt.Errorf("invalid server rebalancer configuration: %w", err)
	}
	if out.riggerFetchLimits, err = s.Rigger.fetchLimits(); err != nil {
		return nil, fmt.Errorf("invalid server rigger configuration: %w", err)
	}
	if out.riggerEvaluationSteps, err = s.Rigger.evaluationSteps(); err != nil {
		return nil, fmt.Errorf("invalid server rigger configuration: %w", err)
	}
	if out.riggerProcessLimits, err = s.Rigger.processLimits(); err != nil {
		return nil, fmt.Errorf("invalid server rigger configuration: %w", err)
	}
	if out.secretsAudit, err = s.Secrets.toAuditFileConfig(); err != nil {
		return nil, err
	}
	if out.secretsExpiryWarning, err = s.Secrets.expiryWarning(); err != nil {
		return nil, err
	}
	if out.secretsOperatorTimeout, err = s.Secrets.operatorTimeout(); err != nil {
		return nil, err
	}
	return out, nil
}

// convertNorcaClientBlocks validates the Norca blocks of the client
// configuration (dns, consul_compat, secrets with vault_compat) and returns
// the client's secrets configuration. vault is the agent's vault block: the
// vault secret provider needs it enabled. The agent runs it when it starts
// the client and config validate runs it on the files.
func convertNorcaClientBlocks(c *ClientConfig, vault *config.VaultConfig) (*clientconfig.SecretsConfig, error) {
	if c == nil {
		return nil, nil
	}
	if err := c.DNS.Validate(); err != nil {
		return nil, fmt.Errorf("invalid dns config: %v", err)
	}
	if err := c.ConsulCompat.Validate(); err != nil {
		return nil, fmt.Errorf("invalid consul_compat config: %v", err)
	}
	secretsConf, err := c.Secrets.toClientConfig()
	if err != nil {
		return nil, fmt.Errorf("invalid client secrets config: %v", err)
	}
	if err := secretsConf.Validate(func(name string) bool {
		return name == structs.SecretProviderNorca ||
			(name == structs.SecretProviderVault && vault != nil && vault.IsEnabled())
	}); err != nil {
		return nil, fmt.Errorf("invalid client secrets config: %v", err)
	}
	return secretsConf, nil
}

// validateNorcaBlocks runs the value checks of the Norca blocks the agent
// runs when it starts, for the enabled server and client.
func validateNorcaBlocks(c *Config) error {
	var serverBus *bus.Config
	if c.Server != nil && c.Server.Enabled {
		blocks, err := convertNorcaServerBlocks(c.Server, c.Ports)
		if err != nil {
			return err
		}
		serverBus = blocks.bus
	}
	if c.Client != nil && c.Client.Enabled {
		if _, err := convertNorcaClientBlocks(c.Client, c.Vault); err != nil {
			return err
		}
		if err := validateAllocMigrate(c); err != nil {
			return err
		}
	}
	// the otlp block of telemetry; its files are read when the agent starts
	if c.Telemetry != nil {
		s, err := telemetry.Resolve(c.Telemetry.OTLP)
		if err != nil {
			return err
		}
		if s != nil && s.Logs.Events.Enabled && serverBus != nil {
			if err := validateEventExport(s.Logs.Events.Topics, serverBus); err != nil {
				return fmt.Errorf("telemetry.otlp.logs.events: %w", err)
			}
		}
	}
	return nil
}

// validateEventExport checks that a server publishes what its event export
// reads: the events of the system bus, of every exported topic. A client
// has no event stream; the agent warns that the export does nothing there.
func validateEventExport(topics []string, b *bus.Config) error {
	if !b.Enabled || !b.Events.Enabled {
		return errors.New("the export reads the event stream of the system bus: it needs server.bus and its events enabled")
	}
	if slices.Contains(b.Events.Topics, string(structs.TopicAll)) {
		return nil
	}
	var missing []string
	for _, t := range topics {
		if !slices.Contains(b.Events.Topics, t) {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the topics %q are not in server.bus.events.topics, so they are never exported", missing)
	}
	return nil
}

// validateAllocMigrate checks the alloc_migrate setting of the client: its own
// values, and that its port is not one the agent binds for something else.
// The ports are compared as configured: a port of 0 is "default" and is
// skipped; DefaultConfig fills the defaults before the agent validates.
func validateAllocMigrate(c *Config) error {
	am := c.Client.AllocMigrate
	if err := am.Validate(); err != nil {
		return fmt.Errorf("invalid client.alloc_migrate: %w", err)
	}
	port := clientconfig.DefaultAllocMigratePort
	if am != nil && am.Port != nil {
		port = *am.Port
	}
	if c.Ports == nil {
		return nil
	}
	for _, p := range []struct {
		key  string
		port int
	}{
		{"ports.http", c.Ports.HTTP},
		{"ports.rpc", c.Ports.RPC},
		{"ports.serf", c.Ports.Serf},
		{"ports.bus", c.Ports.Bus},
		{"ports.bus_cluster", c.Ports.BusCluster},
		{"ports.bus_leafnode", c.Ports.BusLeafNode},
	} {
		if p.port != 0 && p.port == port {
			return fmt.Errorf("invalid client.alloc_migrate: port %d is also %s", port, p.key)
		}
	}
	return nil
}

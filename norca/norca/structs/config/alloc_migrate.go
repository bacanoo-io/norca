// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"fmt"
	"slices"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
)

// AllocMigrateConfig is the client setting alloc_migrate: how the client
// copies the data of a previous allocation when ephemeral_disk migrate is on.
type AllocMigrateConfig struct {
	// Mode is the path of the copy: auto (default), direct or relay.
	Mode *string `hcl:"mode"`

	// Port is the port of the listener that serves the data to a replacement
	// allocation in the same datacenter. Defaults to 4651.
	Port *int `hcl:"port"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

func (a *AllocMigrateConfig) Copy() *AllocMigrateConfig {
	if a == nil {
		return nil
	}

	na := new(AllocMigrateConfig)
	na.Mode = pointer.Copy(a.Mode)
	na.Port = pointer.Copy(a.Port)
	na.ExtraKeysHCL = slices.Clone(a.ExtraKeysHCL)
	return na
}

// Merge returns the setting with the fields of o set over the fields of a.
func (a *AllocMigrateConfig) Merge(o *AllocMigrateConfig) *AllocMigrateConfig {
	switch {
	case a == nil:
		return o.Copy()
	case o == nil:
		return a.Copy()
	default:
		na := a.Copy()
		if o.Mode != nil {
			na.Mode = pointer.Copy(o.Mode)
		}
		if o.Port != nil {
			na.Port = pointer.Copy(o.Port)
		}
		return na
	}
}

// Validate checks the mode and the range of the port. The check of the port
// against the other ports of the agent is made by the agent.
func (a *AllocMigrateConfig) Validate() error {
	if a == nil {
		return nil
	}
	if a.Mode != nil {
		switch *a.Mode {
		case "auto", "direct", "relay":
		default:
			return fmt.Errorf("alloc_migrate mode %q is not valid: use auto, direct or relay", *a.Mode)
		}
	}
	if a.Port != nil && (*a.Port < 1 || *a.Port > 65535) {
		return fmt.Errorf("alloc_migrate port %d is not valid: use a port from 1 to 65535", *a.Port)
	}
	return nil
}

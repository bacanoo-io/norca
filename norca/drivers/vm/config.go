// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/bacanoo-io/norca/norca/drivers/vm/store"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/plugins/shared/hclspec"
)

// configSpec is the config of the plugin.
var configSpec = hclspec.NewObject(map[string]*hclspec.Spec{
	"enabled":             withDefault("enabled", "bool", "false"),
	"socket":              hclspec.NewAttr("socket", "string", false),
	"migration_interface": hclspec.NewAttr("migration_interface", "string", false),
	"migration_address":   hclspec.NewAttr("migration_address", "string", false),
	"pool": hclspec.NewBlockMap("pool", []string{"name"}, hclspec.NewObject(map[string]*hclspec.Spec{
		"path":       hclspec.NewAttr("path", "string", true),
		"reserved":   withDefault("reserved", "string", `"10%"`),
		"overcommit": withDefault("overcommit", "number", "1.0"),
	})),
	"image_cache": hclspec.NewDefault(
		hclspec.NewBlock("image_cache", false, hclspec.NewObject(map[string]*hclspec.Spec{
			"pool":     hclspec.NewAttr("pool", "string", false),
			"max_size": withDefault("max_size", "string", `"50GiB"`),
		})),
		hclspec.NewLiteral(`{ max_size = "50GiB" }`),
	),
})

// taskSpec is the config of a task. The servers know the same keys, see
// structs.ParseVMTaskConfig.
var taskSpec = hclspec.NewObject(map[string]*hclspec.Spec{
	"image":        hclspec.NewAttr("image", "string", true),
	"image_digest": hclspec.NewAttr("image_digest", "string", false),
	"root_size":    hclspec.NewAttr("root_size", "string", true),
	"vcpus":        hclspec.NewAttr("vcpus", "number", false),
	"firmware":     withDefault("firmware", "string", `"uefi"`),
	"agent":        withDefault("agent", "bool", "false"),
	"hypervisor":   withDefault("hypervisor", "string", `"qemu"`),
	"pool":         hclspec.NewAttr("pool", "string", false),
	"user_data":    hclspec.NewAttr("user_data", "string", false),
	"console_log":  withDefault("console_log", "bool", "true"),
	"qemu": hclspec.NewBlock("qemu", false, hclspec.NewObject(map[string]*hclspec.Spec{
		"machine": hclspec.NewAttr("machine", "string", false),
	})),
})

func withDefault(name, kind, value string) *hclspec.Spec {
	return hclspec.NewDefault(hclspec.NewAttr(name, kind, false), hclspec.NewLiteral(value))
}

// Config is the config of the plugin.
type Config struct {
	Enabled bool `codec:"enabled"`

	// Socket is that of the hypervisor, or empty to look for it.
	Socket string `codec:"socket"`

	// The address where this host takes VMs that move, or the interface that has it.
	// The address counts if both are there.
	MigrationInterface string `codec:"migration_interface"`
	MigrationAddress   string `codec:"migration_address"`

	Pools      map[string]PoolConfig `codec:"pool"`
	ImageCache CacheConfig           `codec:"image_cache"`

	// NodeID and StateDir come from the client. StateDir outlives the host.
	NodeID   string `codec:"-"`
	StateDir string `codec:"-"`
}

type PoolConfig struct {
	Path       string  `codec:"path"`
	Reserved   string  `codec:"reserved"`
	Overcommit float64 `codec:"overcommit"`
}

type CacheConfig struct {
	Pool    string `codec:"pool"`
	MaxSize string `codec:"max_size"`
}

// validate finds what is wrong whatever the host is. The store and the hypervisor look at
// the rest.
func (c *Config) validate() error {
	var errs []error
	if len(c.Pools) == 0 {
		errs = append(errs, errors.New("a pool is needed for the disks of the VMs"))
	}
	for _, name := range c.poolNames() {
		// A job cannot name another one.
		if !structs.ValidVMPoolName(name) {
			errs = append(errs, fmt.Errorf("%q cannot be the name of a pool", name))
		}
	}
	if c.ImageCache.Pool == "" && len(c.Pools) > 1 {
		errs = append(errs, errors.New("image_cache.pool is needed, because there are several pools"))
	}
	if _, ok := c.Pools[c.ImageCache.Pool]; !ok && c.ImageCache.Pool != "" {
		errs = append(errs, fmt.Errorf("image_cache.pool: there is no pool %q", c.ImageCache.Pool))
	}
	if a := c.MigrationAddress; a != "" {
		if addr, err := netip.ParseAddr(a); err != nil || addr.Zone() != "" || addr.IsUnspecified() {
			errs = append(errs, fmt.Errorf("migration_address: %q is not an address of this host", a))
		}
	}
	return errors.Join(errs...)
}

func (c *Config) poolNames() []string {
	names := make([]string, 0, len(c.Pools))
	for name := range c.Pools {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// storePools returns the pools in the order of their names.
func (c *Config) storePools() []store.PoolConfig {
	var pools []store.PoolConfig
	for _, name := range c.poolNames() {
		p := c.Pools[name]
		pools = append(pools, store.PoolConfig{Name: name, Path: p.Path, Reserved: p.Reserved, Overcommit: p.Overcommit})
	}
	return pools
}

// TaskConfig is the config of a task.
type TaskConfig struct {
	Image       string `codec:"image"`
	ImageDigest string `codec:"image_digest"`
	RootSize    string `codec:"root_size"`
	VCPUs       int    `codec:"vcpus"`
	Firmware    string `codec:"firmware"`
	Agent       bool   `codec:"agent"`
	Hypervisor  string `codec:"hypervisor"`
	Pool        string `codec:"pool"`
	UserData    string `codec:"user_data"`
	ConsoleLog  bool   `codec:"console_log"`
	QEMU        *struct {
		Machine string `codec:"machine"`
	} `codec:"qemu"`
}

// vmConfig is a config that was checked.
type vmConfig struct {
	*structs.VMTaskConfig
	Pool     string
	UserData string // the path of a file in the directory of the task

	ConsoleLog bool // the output of the console goes to the log of the task
}

// readTaskConfig reads the config of a task that starts. The client has replaced its
// variables, and their values can be anything, so all that the servers checked is checked
// again by the same rules.
func readTaskConfig(cfg *drivers.TaskConfig) (*vmConfig, error) {
	var c TaskConfig
	if err := cfg.DecodeDriverConfig(&c); err != nil {
		return nil, fmt.Errorf("the config of the task cannot be read: %w", err)
	}
	raw := map[string]any{"image": c.Image, "root_size": c.RootSize, "agent": c.Agent, "console_log": c.ConsoleLog}
	for key, value := range map[string]string{"image_digest": c.ImageDigest, "firmware": c.Firmware,
		"hypervisor": c.Hypervisor, "pool": c.Pool, "user_data": c.UserData} {
		if value != "" {
			raw[key] = value
		}
	}
	if c.VCPUs != 0 {
		raw["vcpus"] = c.VCPUs
	}
	if c.QEMU != nil && c.QEMU.Machine != "" {
		raw["qemu"] = map[string]any{"machine": c.QEMU.Machine}
	}
	return readJobConfig(raw)
}

// readJobConfig reads the config of a task as it is in the job.
func readJobConfig(raw map[string]any) (*vmConfig, error) {
	parsed, err := structs.ParseVMTaskConfig(raw)
	if err != nil {
		return nil, err
	}
	if parsed.ImageDigest == "" {
		return nil, errors.New("config.image_digest is missing: the servers fill it in when the job is submitted")
	}
	c := &vmConfig{VMTaskConfig: parsed}
	c.Pool, _ = raw["pool"].(string)
	c.UserData, _ = raw["user_data"].(string)
	c.ConsoleLog = raw["console_log"] != false // without the key it is on
	return c, nil
}

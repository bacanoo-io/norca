// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/vm/store"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/hclutils"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

const testDigest = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func TestConfig_Defaults(t *testing.T) {
	ci.Parallel(t)
	var c Config
	hclutils.NewConfigParser(configSpec).ParseHCL(t, `config {
		enabled           = true
		migration_address = "10.9.0.4"
		pool "local" { path = "/var/lib/norca-vms" }
		pool "fast" {
			path       = "/srv/fast"
			reserved   = "20GiB"
			overcommit = 1.5
		}
		image_cache { pool = "local" }
	}`, &c)
	must.True(t, c.Enabled)
	must.Eq(t, "10.9.0.4", c.MigrationAddress)
	must.Eq(t, CacheConfig{Pool: "local", MaxSize: "50GiB"}, c.ImageCache)
	must.Eq(t, []store.PoolConfig{
		{Name: "fast", Path: "/srv/fast", Reserved: "20GiB", Overcommit: 1.5},
		{Name: "local", Path: "/var/lib/norca-vms", Reserved: "10%", Overcommit: 1},
	}, c.storePools())
	must.NoError(t, c.validate())

	c = Config{}
	hclutils.NewConfigParser(configSpec).ParseHCL(t, `config { }`, &c)
	must.False(t, c.Enabled)
	must.Eq(t, "50GiB", c.ImageCache.MaxSize)
}

func TestConfig_Validate(t *testing.T) {
	ci.Parallel(t)
	pools := func(names ...string) map[string]PoolConfig {
		all := map[string]PoolConfig{}
		for _, name := range names {
			all[name] = PoolConfig{Path: "/" + name}
		}
		return all
	}
	for name, tc := range map[string]struct {
		c    Config
		want string
	}{
		"right":               {Config{Pools: pools("a")}, ""},
		"no pool":             {Config{}, "a pool is needed"},
		"name of a pool":      {Config{Pools: pools("../a")}, "cannot be the name"},
		"no pool for images":  {Config{Pools: pools("a", "b")}, "image_cache.pool is needed"},
		"other pool":          {Config{Pools: pools("a"), ImageCache: CacheConfig{Pool: "b"}}, `there is no pool "b"`},
		"address":             {Config{Pools: pools("a"), MigrationAddress: "10.0.0.1:80"}, "migration_address"},
		"address of all":      {Config{Pools: pools("a"), MigrationAddress: "0.0.0.0"}, "migration_address"},
		"address with a zone": {Config{Pools: pools("a"), MigrationAddress: "fe80::1%eth0"}, "migration_address"},
		"address with IPv6":   {Config{Pools: pools("a"), MigrationAddress: "2001:db8::1"}, ""},
	} {
		err := tc.c.validate()
		if tc.want == "" {
			must.NoError(t, err, must.Sprint(name))
			continue
		}
		must.ErrorContains(t, err, tc.want, must.Sprint(name))
	}
}

// The servers refuse a key that they do not know, so both have the same ones.
func TestTaskSpec_KeysOfTheServers(t *testing.T) {
	ci.Parallel(t)
	keysOfServers := func(config map[string]any) []string {
		_, err := structs.ParseVMTaskConfig(config)
		must.ErrorContains(t, err, `the key "nothing" is unknown, there are `)
		_, list, _ := strings.Cut(err.Error(), `the key "nothing" is unknown, there are `)
		list, _, _ = strings.Cut(list, "\n")
		return slices.Sorted(slices.Values(strings.Split(list, ", ")))
	}
	keys := taskSpec.GetObject().GetAttributes()
	must.Eq(t, keysOfServers(map[string]any{"nothing": 1}), slices.Sorted(maps.Keys(keys)))

	qemu := keys["qemu"].GetBlockValue().GetNested().GetObject().GetAttributes()
	must.Eq(t, keysOfServers(map[string]any{"image": "a", "root_size": "1GiB", "qemu": map[string]any{"nothing": 1}}),
		slices.Sorted(maps.Keys(qemu)))
}

func TestReadTaskConfig(t *testing.T) {
	ci.Parallel(t)
	read := func(text string) (*vmConfig, error) {
		var c *TaskConfig
		hclutils.NewConfigParser(taskSpec).ParseHCL(t, "config {\n"+text+"\n}", &c)
		cfg := &drivers.TaskConfig{}
		must.NoError(t, cfg.EncodeConcreteDriverConfig(&c))
		return readTaskConfig(cfg)
	}
	const least = "image = \"public/debian-13\"\nroot_size = \"20GiB\"\nimage_digest = \"" + testDigest + "\"\n"
	c, err := read(least)
	must.NoError(t, err)
	must.Eq(t, &vmConfig{ConsoleLog: true, VMTaskConfig: &structs.VMTaskConfig{Image: "public/debian-13", ImageDigest: testDigest,
		RootSize: 20 << 30, Firmware: "uefi", Hypervisor: "qemu"}}, c)

	c, err = read(least + `vcpus = 2
		agent     = true
		firmware  = "bios"
		pool      = "fast"
		user_data = "secrets/user-data"
		console_log = false
		qemu { machine = "pc-q35-7.2" }`)
	must.NoError(t, err)
	must.Eq(t, &vmConfig{Pool: "fast", UserData: "secrets/user-data", VMTaskConfig: &structs.VMTaskConfig{
		Image: "public/debian-13", ImageDigest: testDigest, RootSize: 20 << 30, VCPUs: 2, Agent: true,
		Firmware: "bios", Hypervisor: "qemu", QEMUMachine: "pc-q35-7.2"}}, c)

	c, err = readJobConfig(map[string]any{"image": "public/debian-13", "root_size": "20GiB", "image_digest": testDigest})
	must.NoError(t, err)
	must.True(t, c.ConsoleLog) // a job has only the keys that its author wrote

	_, err = read("image = \"public/debian-13\"\nroot_size = \"20GiB\"")
	must.ErrorContains(t, err, "image_digest")

	// A variable that the client replaced can have any value. The error does not have it.
	for _, wrong := range []string{`user_data = "secrets/../../hidden"`, `user_data = "/hidden"`, `pool = "../hidden"`,
		`qemu { machine = "hidden" }`, `firmware = "hidden"`} {
		_, err := read(least + wrong)
		must.Error(t, err, must.Sprint(wrong))
		must.StrNotContains(t, err.Error(), "hidden")
	}
}

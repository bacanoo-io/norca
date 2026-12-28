// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package host

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHostUtils(t *testing.T) {
	mounts := mountedPaths()
	require.NotEmpty(t, mounts)

	du, err := diskUsage("/")
	require.NoError(t, err)
	require.NotZero(t, du.DiskMB)
	require.NotZero(t, du.UsedMB)
}

func TestMakeHostData(t *testing.T) {

	host, err := MakeHostData()
	require.NoError(t, err)
	require.NotEmpty(t, host.OS)
	require.NotEmpty(t, host.Network)
	require.NotEmpty(t, host.ResolvConf)
	require.NotEmpty(t, host.Hosts)
	require.NotEmpty(t, host.Disk)
	require.NotEmpty(t, host.Environment)
}

// TestDiskUsage asserts that the total size of a disk is not smaller than what
// is used of it. It runs on every platform.
func TestDiskUsage(t *testing.T) {
	du, err := diskUsage(t.TempDir())
	require.NoError(t, err)
	require.Positive(t, du.UsedMB)
	require.GreaterOrEqual(t, du.DiskMB, du.UsedMB)
}

// TestDiskUsages asserts that a disk that does not answer costs its own usage, and
// neither the other ones nor the answer.
func TestDiskUsages(t *testing.T) {
	never := make(chan struct{})
	defer close(never)
	usage := func(path string) (DiskUsage, error) {
		switch path {
		case "/dead":
			<-never
		case "/none":
			return DiskUsage{}, errors.New("no disk")
		}
		return DiskUsage{DiskMB: 2, UsedMB: 1}, nil
	}

	got := diskUsages([]string{"/dead", "/none", "/", "/data"}, 500*time.Millisecond, usage)
	require.Equal(t, map[string]DiskUsage{"/": {DiskMB: 2, UsedMB: 1}, "/data": {DiskMB: 2, UsedMB: 1}}, got)
	require.Empty(t, diskUsages(nil, time.Second, usage))
}

// TestEnvironment asserts that the host data has the names of all environment
// variables, and only the values that can't be a credential.
func TestEnvironment(t *testing.T) {
	hidden := []string{
		"VAULT_TOKEN", "ryanSECRETS", "PGPASSWORD", "CONSUL_HTTP_AUTH", "HTTPS_PROXY", "AWS_ACCESS_KEY_ID",
		"OTEL_EXPORTER_OTLP_HEADERS", "MY_SETTING", "NORCA_ADDR",
	}
	for _, name := range hidden {
		t.Setenv(name, "https://user:value@example.com")
	}
	t.Setenv("EMPTY_SETTING", "")
	t.Setenv("GOMAXPROCS", "4")
	t.Setenv("GODEBUG", "madvdontneed=1,gctrace=0")

	env := environment()
	for _, name := range append(hidden, "EMPTY_SETTING") {
		require.Equal(t, "<redacted>", env[name], name)
	}
	require.Equal(t, "4", env["GOMAXPROCS"])
	require.Equal(t, "madvdontneed=1,gctrace=0", env["GODEBUG"])
}

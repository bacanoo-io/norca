// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows
// +build !windows

package hostnames

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/stretchr/testify/require"
)

func TestGenerateEtcHostsMount(t *testing.T) {

	testCases := []struct {
		name        string
		spec        *drivers.NetworkIsolationSpec
		extraHosts  []string
		expected    []string
		expectedErr string
	}{
		{
			name: "no-spec",
		},
		{
			name: "no-hosts-config",
			spec: &drivers.NetworkIsolationSpec{Mode: drivers.NetIsolationModeGroup},
		},
		{
			name: "base-case",
			spec: &drivers.NetworkIsolationSpec{
				Mode: drivers.NetIsolationModeGroup,
				HostsConfig: &drivers.HostsConfig{
					Address:  "192.168.1.1",
					Hostname: "xyzzy",
				},
			},
			expected: []string{
				"192.168.1.1 xyzzy",
			},
		},
		{
			name: "with-valid-extra-hosts",
			spec: &drivers.NetworkIsolationSpec{
				Mode: drivers.NetIsolationModeGroup,
				HostsConfig: &drivers.HostsConfig{
					Address:  "192.168.1.1",
					Hostname: "xyzzy",
				},
			},
			extraHosts: []string{
				"apple:192.168.1.2",
				"banana:2001:0db8:85a3:0000:0000:8a2e:0370:7334",
			},
			expected: []string{
				"192.168.1.1 xyzzy",
				"192.168.1.2 apple",
				"2001:0db8:85a3:0000:0000:8a2e:0370:7334 banana",
			},
		},
		{
			name: "invalid-extra-hosts-syntax",
			spec: &drivers.NetworkIsolationSpec{
				Mode: drivers.NetIsolationModeGroup,
				HostsConfig: &drivers.HostsConfig{
					Address:  "192.168.1.1",
					Hostname: "xyzzy",
				},
			},
			extraHosts:  []string{"apple192.168.1.2"},
			expectedErr: "invalid hosts entry \"apple192.168.1.2\"",
		},
		{
			name: "invalid-extra-hosts-bad-ip",
			spec: &drivers.NetworkIsolationSpec{
				Mode: drivers.NetIsolationModeGroup,
				HostsConfig: &drivers.HostsConfig{
					Address:  "192.168.1.1",
					Hostname: "xyzzy",
				},
			},
			extraHosts:  []string{"apple:192.168.1.256"},
			expectedErr: "invalid IP address \"apple:192.168.1.256\"",
		},
	}
	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			taskDir := t.TempDir()
			dest := filepath.Join(taskDir, "hosts")

			got, err := GenerateEtcHostsMount(taskDir, tc.spec, tc.extraHosts)

			if tc.expectedErr != "" {
				require.EqualError(err, tc.expectedErr)
			} else {
				require.NoError(err)
			}
			if len(tc.expected) == 0 {
				require.Nil(got)
			} else {
				require.NotNil(got)
				require.FileExists(dest)
				tmpHosts, err := os.ReadFile(dest)
				require.NoError(err)
				for _, line := range tc.expected {
					require.Contains(string(tmpHosts), line)
				}
			}
		})
	}
}

// The hosts file follows the network of the allocation when that is made
// again, and keeps what the tasks have added.
func TestUpdateEtcHosts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts")
	conf := func(address, hostname string) *drivers.HostsConfig {
		return &drivers.HostsConfig{Address: address, Hostname: hostname}
	}

	// no driver has written one
	require.NoError(t, UpdateEtcHosts(dir, "172.26.0.2", conf("172.26.0.9", "new")))
	require.NoFileExists(t, path)

	_, err := GenerateEtcHostsMount(dir, &drivers.NetworkIsolationSpec{
		Mode:        drivers.NetIsolationModeGroup,
		HostsConfig: conf("172.26.0.2", "old"),
	}, []string{"db:10.0.0.1"})
	require.NoError(t, err)
	generated, err := os.ReadFile(path)
	require.NoError(t, err)
	added := "172.26.0.2\talias other\n172.26.0.20 neighbour\n"
	require.NoError(t, os.WriteFile(path, append(generated, added...), 0o644))

	require.NoError(t, UpdateEtcHosts(dir, "172.26.0.2", conf("172.26.0.9", "new")))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, strings.Replace(string(generated), "172.26.0.2 old", "172.26.0.9 new", 1)+
		"172.26.0.9\talias other\n172.26.0.20 neighbour\n", string(got))

	// a file that a task has blown up is left alone
	require.NoError(t, os.Truncate(path, maxHostsFile+1))
	require.Error(t, UpdateEtcHosts(dir, "172.26.0.9", conf("172.26.0.2", "new")))
}

// The file is on the host, in a directory that tasks may have changed: a link there
// is neither written through nor mounted.
func TestGenerateEtcHostsMount_Link(t *testing.T) {
	spec := &drivers.NetworkIsolationSpec{
		Mode:        drivers.NetIsolationModeGroup,
		HostsConfig: &drivers.HostsConfig{Address: "192.168.1.1", Hostname: "xyzzy"},
	}
	host := t.TempDir()
	existing := filepath.Join(host, "existing")
	require.NoError(t, os.WriteFile(existing, nil, 0o600))
	for _, target := range []string{existing, filepath.Join(host, "new"), host} {
		allocDir := t.TempDir()
		require.NoError(t, os.Symlink(target, filepath.Join(allocDir, "hosts")))
		_, err := GenerateEtcHostsMount(allocDir, spec, nil)
		require.Error(t, err)
	}
	require.NoFileExists(t, filepath.Join(host, "new"))
}

// The update does not go through a link either.
func TestUpdateEtcHosts_Link(t *testing.T) {
	const content = "172.26.0.2 host\n"
	target := filepath.Join(t.TempDir(), "hosts")
	require.NoError(t, os.WriteFile(target, []byte(content), 0o644))
	conf := &drivers.HostsConfig{Address: "172.26.0.9", Hostname: "new"}

	for name, link := range map[string]func(string, string) error{"symbolic": os.Symlink, "hard": os.Link} {
		allocDir := t.TempDir()
		require.NoError(t, link(target, filepath.Join(allocDir, "hosts")), name)
		require.Error(t, UpdateEtcHosts(allocDir, "172.26.0.2", conf), name)
	}
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, content, string(got))
}

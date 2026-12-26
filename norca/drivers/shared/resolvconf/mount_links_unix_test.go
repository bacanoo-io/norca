// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package resolvconf

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// The file is made anew in the directory of the task, whatever is in its place.
func TestGenerateDNSMount_Links(t *testing.T) {
	ci.Parallel(t)
	for name, conf := range map[string]*drivers.DNSConfig{
		"system":     nil,
		"configured": {Servers: []string{"192.0.2.1"}, Searches: []string{"example.com"}, Options: []string{"ndots:2"}},
	} {
		t.Run(name, func(t *testing.T) {
			host := filepath.Join(t.TempDir(), "file")
			must.NoError(t, os.WriteFile(host, []byte("host"), 0o600))
			for kind, link := range map[string]func(string, string) error{"soft": os.Symlink, "hard": os.Link} {
				taskDir := filepath.Join(t.TempDir(), "web")
				must.NoError(t, os.Mkdir(taskDir, 0o777))
				path := filepath.Join(taskDir, "resolv.conf")
				if err := link(host, path); err != nil {
					t.Logf("no %s link here: %v", kind, err)
					continue
				}
				mount, err := GenerateDNSMount(taskDir, conf)
				must.NoError(t, err)
				must.Eq(t, path, mount.HostPath)
				b, err := os.ReadFile(host)
				must.NoError(t, err)
				must.Eq(t, "host", string(b))
				fi, err := os.Lstat(path)
				must.NoError(t, err)
				must.Eq(t, 0o644, fi.Mode())
				if conf != nil {
					b, err = os.ReadFile(path)
					must.NoError(t, err)
					must.Eq(t, "search example.com\nnameserver 192.0.2.1\noptions ndots:2\n", string(b))
				}
				entries, err := os.ReadDir(filepath.Dir(taskDir))
				must.NoError(t, err)
				must.Len(t, 1, entries)
			}
		})
	}
}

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
	"github.com/shoenig/test/must"
)

// TestServerConfig_WorkerShutdownTimeout follows server.worker_shutdown_timeout
// from the config file through the merge of several files to the server
// config: unset keeps the server default, 0 is kept as "do not wait", and a
// negative value is refused.
func TestServerConfig_WorkerShutdownTimeout(t *testing.T) {
	ci.Parallel(t)

	// parse writes one config file per entry and parses it; an empty entry
	// is a server block without the option.
	parse := func(t *testing.T, values ...string) *Config {
		t.Helper()
		conf := DevConfig(nil)
		for i, v := range values {
			body := "server {\n  enabled = true\n"
			if v != "" {
				body += "  worker_shutdown_timeout = \"" + v + "\"\n"
			}
			body += "}\n"
			path := filepath.Join(t.TempDir(), "agent.hcl")
			must.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			parsed, err := ParseConfigFile(path)
			must.NoError(t, err, must.Sprintf("file %d", i))
			conf = conf.Merge(parsed)
		}
		must.NoError(t, conf.normalizeAddrs())
		return conf
	}

	cases := []struct {
		name   string
		files  []string
		parsed *time.Duration
		want   time.Duration
		err    string
	}{
		{name: "unset keeps the server default", files: []string{""}, want: 30 * time.Second},
		{name: "a set value", files: []string{"45s"}, parsed: pointer.Of(45 * time.Second), want: 45 * time.Second},
		{name: "zero does not wait", files: []string{"0s"}, parsed: pointer.Of(time.Duration(0)), want: 0},
		{name: "a later file wins", files: []string{"45s", "2m"}, parsed: pointer.Of(2 * time.Minute), want: 2 * time.Minute},
		{name: "a later file without it keeps the earlier one", files: []string{"0s", ""}, parsed: pointer.Of(time.Duration(0)), want: 0},
		{name: "negative is refused", files: []string{"-1s"}, parsed: pointer.Of(-time.Second),
			err: "worker_shutdown_timeout must not be negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conf := parse(t, tc.files...)
			must.Eq(t, tc.parsed, conf.Server.WorkerShutdownTimeout)

			// a copy of the agent config, as a reload makes, keeps the value
			must.Eq(t, tc.parsed, conf.Copy().Server.WorkerShutdownTimeout)

			sc, err := convertServerConfig(conf)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				return
			}
			must.NoError(t, err)
			must.Eq(t, tc.want, sc.WorkerShutdownTimeout)
		})
	}

	t.Run("not a duration", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "agent.hcl")
		must.NoError(t, os.WriteFile(path, []byte("server {\n  worker_shutdown_timeout = \"soon\"\n}\n"), 0o600))
		_, err := ParseConfigFile(path)
		must.ErrorContains(t, err, "server.worker_shutdown_timeout can't parse time duration soon")
	})
}

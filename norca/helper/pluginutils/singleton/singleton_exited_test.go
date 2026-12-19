// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package singleton

import (
	"errors"
	"testing"

	log "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"

	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/base"
)

// TestSingletonLoader_KillsExitedInstance gets a plugin whose process has
// exited. The loader reports the exit and kills the instance, so its client
// gives back its connection.
func TestSingletonLoader_KillsExitedInstance(t *testing.T) {
	cases := []struct {
		name     string
		reattach bool
	}{
		{name: "dispense"},
		{name: "reattach", reattach: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kills := 0
			exited := &loader.MockInstance{
				KillF:   func() { kills++ },
				ExitedF: func() bool { return true },
			}
			catalog := &loader.MockCatalog{
				DispenseF: func(string, string, *base.AgentConfig, log.Logger) (loader.PluginInstance, error) {
					return exited, nil
				},
				ReattachF: func(string, string, *plugin.ReattachConfig) (loader.PluginInstance, error) {
					return exited, nil
				},
			}
			s := NewSingletonLoader(testlog.HCLogger(t), catalog)

			var err error
			if tc.reattach {
				_, err = s.Reattach("fake", base.PluginTypeDevice, &plugin.ReattachConfig{})
			} else {
				_, err = s.Dispense("fake", base.PluginTypeDevice, &base.AgentConfig{}, testlog.HCLogger(t))
			}
			if !errors.Is(err, SingletonPluginExited) {
				t.Fatalf("error = %v, want %v", err, SingletonPluginExited)
			}
			if kills != 1 {
				t.Fatalf("exited instance killed %d times, want 1", kills)
			}
		})
	}
}

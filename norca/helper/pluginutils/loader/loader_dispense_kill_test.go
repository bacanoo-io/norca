// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package loader

import (
	"context"
	"errors"
	"sync"
	"testing"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/device"
	"github.com/bacanoo-io/norca/norca/plugins/shared/hclspec"
)

// configRefusingPlugin is an internal device plugin whose SetConfig fails
// when refuse is set. It keeps the contexts it was made with.
type configRefusingPlugin struct {
	ctx    context.Context
	refuse bool
}

func (p *configRefusingPlugin) PluginInfo() (*base.PluginInfoResponse, error) {
	return &base.PluginInfoResponse{
		Type:              base.PluginTypeDevice,
		PluginApiVersions: []string{device.ApiVersion010},
		PluginVersion:     "0.1.0",
		Name:              "refuser",
	}, nil
}

func (p *configRefusingPlugin) ConfigSchema() (*hclspec.Spec, error) { return nil, nil }

func (p *configRefusingPlugin) SetConfig(*base.Config) error {
	if p.refuse {
		return errors.New("config refused")
	}
	return nil
}

// TestPluginLoader_DispenseKillsRefusedInstance dispenses an internal plugin
// whose SetConfig fails. The instance is not returned, so the loader must
// kill it: for an internal plugin that cancels its context.
func TestPluginLoader_DispenseKillsRefusedInstance(t *testing.T) {
	cases := []struct {
		name       string
		refuse     bool
		wantKilled bool
	}{
		{name: "config taken", refuse: false, wantKilled: false},
		{name: "config refused", refuse: true, wantKilled: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lock sync.Mutex
			var made []*configRefusingPlugin
			factory := func(ctx context.Context, _ log.Logger) interface{} {
				lock.Lock()
				defer lock.Unlock()
				// the loader's own fingerprint instance takes any config
				p := &configRefusingPlugin{ctx: ctx, refuse: tc.refuse && len(made) > 0}
				made = append(made, p)
				return p
			}
			id := PluginID{Name: "refuser", PluginType: base.PluginTypeDevice}
			l, err := NewPluginLoader(&PluginLoaderConfig{
				Logger:            testlog.HCLogger(t),
				PluginDir:         t.TempDir(),
				InternalPlugins:   map[PluginID]*InternalPluginConfig{id: {Factory: factory}},
				SupportedVersions: AgentSupportedApiVersions,
			})
			if err != nil {
				t.Fatal(err)
			}

			instance, err := l.Dispense(id.Name, id.PluginType, &base.AgentConfig{}, testlog.HCLogger(t))
			if tc.refuse != (err != nil) {
				t.Fatalf("Dispense error = %v, want one: %v", err, tc.refuse)
			}
			if instance != nil {
				defer instance.Kill()
			}

			lock.Lock()
			dispensed := made[len(made)-1]
			lock.Unlock()
			if killed := dispensed.ctx.Err() != nil; killed != tc.wantKilled {
				t.Fatalf("dispensed instance killed = %v, want %v", killed, tc.wantKilled)
			}
		})
	}
}

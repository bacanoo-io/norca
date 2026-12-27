// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/state"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// slowLoader is a loader of external plugins whose processes end when release
// is closed.
type slowLoader struct {
	release chan struct{}
}

func (l *slowLoader) APM(string, string, []string, map[string]string) (plugins.APM, error) {
	return nil, errors.New("none")
}

func (l *slowLoader) Strategy(string, string, []string, map[string]string) (plugins.Strategy, error) {
	return nil, errors.New("none")
}

func (l *slowLoader) Shutdown() { <-l.release }

// slowLoaderAutoscaler returns an autoscaler, and a function that returns the
// loaders its runs have made. The store is made in the bubble of the test, whose
// goroutines wait on its channels.
func slowLoaderAutoscaler(t *testing.T) (*Autoscaler, func() []*slowLoader) {
	store := state.TestStateStore(t)
	made := make(chan *slowLoader, 10)
	var loaders []*slowLoader
	cfg := DefaultConfig()
	cfg.Enabled, cfg.PluginDir = true, "plugins"
	a := New(hclog.NewNullLogger(), cfg, &Deps{
		State: func() *state.StateStore { return store },
		ExternalPlugins: func(hclog.Logger, string) ExternalPluginLoader {
			l := &slowLoader{release: make(chan struct{})}
			made <- l
			return l
		},
	})
	return a, func() []*slowLoader {
		synctest.Wait()
		for len(made) > 0 {
			loaders = append(loaders, <-made)
		}
		return loaders
	}
}

// Stop waits until the plugin processes of the run have ended, also when the
// leadership was lost before it, and no run starts after it.
func TestAutoscaler_StopWaitsForPlugins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, loaders := slowLoaderAutoscaler(t)
		a.SetLeader(true)
		must.Len(t, 1, loaders())
		a.SetLeader(false) // returns at once

		stopped := make(chan struct{})
		go func() { a.Stop(); close(stopped) }()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		select {
		case <-stopped:
			t.Error("Stop returned while the plugin processes were still ending")
		default:
		}
		close(loaders()[0].release)
		<-stopped

		a.SetLeader(true)
		must.False(t, a.Running())
		must.Len(t, 1, loaders())
	})
}

// A plugin process that does not end holds Stop for its limit only.
func TestAutoscaler_StopHasALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, loaders := slowLoaderAutoscaler(t)
		a.SetLeader(true)
		must.Len(t, 1, loaders())
		begin := time.Now()
		a.Stop()
		must.Eq(t, 20*time.Second, time.Since(begin))
		close(loaders()[0].release)
	})
}

// A run begins when the plugin processes of the one before it have ended: after
// a leadership that comes back at once there are not two sets of them.
func TestAutoscaler_RunsDoNotOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, loaders := slowLoaderAutoscaler(t)
		a.SetLeader(true)
		must.Len(t, 1, loaders())
		a.SetLeader(false)
		a.SetLeader(true)
		must.Len(t, 1, loaders())
		must.True(t, a.Running())

		close(loaders()[0].release)
		must.Len(t, 2, loaders())
		close(loaders()[1].release)
		a.Stop()
	})
}

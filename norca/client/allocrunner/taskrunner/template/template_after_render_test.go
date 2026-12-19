// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package template

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/consul-template/manager"
)

// killRecorder is a task lifecycle that keeps the kill events.
type killRecorder struct {
	kills chan *structs.TaskEvent
}

func (k *killRecorder) Restart(context.Context, *structs.TaskEvent, bool) error { return nil }
func (k *killRecorder) Signal(*structs.TaskEvent, string) error                 { return nil }
func (k *killRecorder) IsRunning() bool                                         { return true }
func (k *killRecorder) Kill(_ context.Context, event *structs.TaskEvent) error {
	k.kills <- event
	return nil
}

// TestTaskTemplateManager_HandleAfterFirstRender sends a fatal error of the
// runner after the first render, and checks that it fails the task whatever
// the change mode of the templates.
func TestTaskTemplateManager_HandleAfterFirstRender(t *testing.T) {
	cases := []struct {
		name  string
		modes []string
	}{
		{name: "all noop", modes: []string{structs.TemplateChangeModeNoop, structs.TemplateChangeModeNoop}},
		{name: "one noop", modes: []string{structs.TemplateChangeModeNoop, structs.TemplateChangeModeRestart}},
		{name: "restart", modes: []string{structs.TemplateChangeModeRestart}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var templates []*structs.Template
			for _, mode := range tc.modes {
				templates = append(templates, &structs.Template{ChangeMode: mode})
			}
			lifecycle := &killRecorder{kills: make(chan *structs.TaskEvent, 1)}
			tm := &TaskTemplateManager{
				config:     &TaskTemplateManagerConfig{Templates: templates, Lifecycle: lifecycle},
				runner:     &manager.Runner{ErrCh: make(chan error, 1)},
				shutdownCh: make(chan struct{}),
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				tm.handleAfterFirstRender(time.Now())
			}()

			tm.runner.ErrCh <- errors.New("consul: retries exhausted")
			select {
			case event := <-lifecycle.kills:
				if !event.FailsTask {
					t.Fatalf("kill event does not fail the task: %+v", event)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("runner error did not kill the task")
			}

			close(tm.shutdownCh)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("manager did not stop on shutdown")
			}
		})
	}
}

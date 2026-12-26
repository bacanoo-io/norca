// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package template

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bacanoo-io/norca/norca/client/secrets"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	ctconf "github.com/hashicorp/consul-template/config"
)

// The functions that Norca gives consul-template (norcaSecret, the Vault functions of
// the built-in store, file) are external functions, which have no consul-template
// dependencies. So a change of what they return is signaled through an internal
// template of the runner that reads a trigger file: the client rewrites the file, the
// file watch of consul-template renders all templates again, and the usual change modes
// apply to the templates whose output changed.
//
// consul-template reads the trigger by its path, so it is not in the directory of the
// task but beside it, in that of the allocation, where no task can write. No task can
// have the name of the directory (structs.CheckTaskDirName).

const (
	renderTriggerDir  = ".templates"
	renderTriggerFile = "trigger"
	renderTriggerOut  = ".rendered"

	// fileCheckInterval is the time between two looks for changes of the files that
	// the templates read.
	fileCheckInterval = time.Second
)

// renderTriggerPath returns the trigger file for the directory of a task.
func renderTriggerPath(taskDir string) string {
	return filepath.Join(filepath.Dir(taskDir), renderTriggerDir, filepath.Base(taskDir), renderTriggerFile)
}

// renderTriggerTemplate returns the internal template watching the trigger file, nil
// if no template needs it. The trigger file is created.
func renderTriggerTemplate(config *TaskTemplateManagerConfig) (*ctconf.TemplateConfig, error) {
	if !usesTriggeredFunc(config) {
		return nil, nil
	}
	trigger := renderTriggerPath(config.TaskDir)
	if err := writeRenderTrigger(trigger, []byte("0")); err != nil {
		return nil, fmt.Errorf("failed to create the trigger of the templates: %w", err)
	}
	contents := fmt.Sprintf("{{ file %q }}", trigger)
	dest := trigger + renderTriggerOut
	ct := ctconf.DefaultTemplateConfig()
	ct.Contents = &contents
	ct.Destination = &dest
	empty := ""
	ct.Source = &empty
	ct.Finalize()
	return ct, nil
}

func writeRenderTrigger(trigger string, contents []byte) error {
	dir, err := taskfs.MkdirAll(filepath.Dir(filepath.Dir(filepath.Dir(trigger))), filepath.Dir(trigger), 0o700)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.WriteFile(filepath.Base(trigger), contents, 0o600, taskfs.NoOwner)
}

// renderTriggerContent returns what the n-th write puts into the trigger
// file. consul-template notices a change of a file by its size and its
// modification time, read every two seconds. Two writes can fall into one
// tick of the file system clock, so the size must tell them apart: the
// number has a fixed width and every second write has one byte more. The
// file is created with one byte, so the first write differs from it too.
func renderTriggerContent(n uint64) []byte {
	content := fmt.Sprintf("%020d", n)
	if n%2 == 1 {
		content += "\n"
	}
	return []byte(content)
}

// relayChanges rewrites the trigger file whenever a secret or a file changed
// that a template has read.
func (tm *TaskTemplateManager) relayChanges() {
	secretChanges := changesOf(tm.config.Secrets)
	ticker := time.NewTicker(fileCheckInterval)
	defer ticker.Stop()
	// The writes of this task: a counter of the process would give a task
	// every second or third number, and two of its writes the same size.
	var n uint64
	pending := false
	for {
		var files map[string]os.FileInfo
		select {
		case <-tm.shutdownCh:
			return
		case <-secretChanges:
			pending = true
		case <-ticker.C:
			files = tm.files.takeChanged()
		}
		if !pending && len(files) == 0 {
			continue
		}
		n++
		err := writeRenderTrigger(tm.trigger, renderTriggerContent(n))
		pending = pending && err != nil // the next tick tries it again
		if err != nil {
			tm.files.putBack(files)
		}
	}
}

func changesOf(source *secrets.TemplateSource) <-chan struct{} {
	if source == nil {
		return nil
	}
	return source.Changes()
}

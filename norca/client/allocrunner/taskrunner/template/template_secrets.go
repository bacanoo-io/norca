// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package template

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	ctconf "github.com/hashicorp/consul-template/config"
)

// The norcaSecret template function (Norca, norca-doc content/docs/design/secrets-plan.md,
// "Delivery to tasks"). The function is an external function of
// consul-template served by the task's secrets.TemplateSource. Since
// external functions have no consul-template dependencies, a change of a
// secret is signaled through an internal template of the runner that reads
// a trigger file in the task's private directory: the source rewrites the
// file when a secret changes, consul-template's file watch renders all
// templates again, and the usual change modes apply to the templates whose
// output changed.

// Without a Vault integration, the Vault "secret" and "secrets" functions of
// consul-template are replaced by the source's Vault-style functions (phase
// 4, "Vault compatibility"); their changes re-render the templates through
// the same trigger.

const (
	// secretTemplateFunc is the name of the template function.
	secretTemplateFunc = "norcaSecret"

	// secretTemplateFuncAlias is the name the function had before
	// 2026-11-14. Templates written with it keep working.
	secretTemplateFuncAlias = "nomadSecret"

	// vaultSecretTemplateFunc and vaultSecretsTemplateFunc are the Vault
	// template functions of consul-template.
	vaultSecretTemplateFunc  = "secret"
	vaultSecretsTemplateFunc = "secrets"

	secretTriggerFile   = ".nomad-secrets-trigger"
	secretTriggerOut    = ".nomad-secrets-trigger.rendered"
	secretTriggerSubdir = "private"
)

// secretTriggerPath returns the trigger file of a task directory.
func secretTriggerPath(taskDir string) string {
	return filepath.Join(taskDir, secretTriggerSubdir, secretTriggerFile)
}

// usesNorcaSecret reports whether a template calls norcaSecret, or the Vault
// secret function when the source serves it, from its embedded data or its
// source file. A false positive only adds the trigger template, so a source
// that can't be read counts as one that calls it.
func usesNorcaSecret(config *TaskTemplateManagerConfig) bool {
	names := []string{strings.ToLower(secretTemplateFunc), strings.ToLower(secretTemplateFuncAlias)}
	if config.Secrets.ServesVault() {
		// "secret" is part of both names too.
		names = []string{vaultSecretTemplateFunc}
	}
	calls := func(text string) bool {
		text = strings.ToLower(text)
		for _, name := range names {
			if strings.Contains(text, name) {
				return true
			}
		}
		return false
	}
	taskEnv := config.EnvBuilder.Build()
	for _, tmpl := range config.Templates {
		if calls(tmpl.EmbeddedTmpl) {
			return true
		}
		if tmpl.SourcePath != "" {
			src, _ := taskEnv.ClientPath(tmpl.SourcePath, false)
			text, err := readSource(taskEnv, src)
			if err != nil && !errors.Is(err, os.ErrNotExist) || calls(text) {
				return true
			}
		}
	}
	return false
}

func readSource(taskEnv *taskenv.TaskEnv, path string) (string, error) {
	f, err := taskEnv.OpenClientFile(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	return string(b), err
}

// secretTriggerTemplate returns the internal template watching the trigger
// file, nil if no template calls norcaSecret. The trigger file is created.
func secretTriggerTemplate(config *TaskTemplateManagerConfig) (*ctconf.TemplateConfig, error) {
	if config.Secrets == nil || !usesNorcaSecret(config) {
		return nil, nil
	}
	trigger := secretTriggerPath(config.TaskDir)
	private, err := openTriggerDir(trigger)
	if err != nil {
		return nil, fmt.Errorf("failed to create the secret template trigger: %v", err)
	}
	defer private.Close()
	if fi, err := private.Lstat(secretTriggerFile); err != nil || !fi.Mode().IsRegular() {
		if err := private.WriteFile(secretTriggerFile, []byte("0"), 0o600, taskfs.NoOwner); err != nil {
			return nil, fmt.Errorf("failed to create the secret template trigger: %v", err)
		}
	}
	contents := fmt.Sprintf("{{ file %q }}", trigger)
	dest := filepath.Join(filepath.Dir(trigger), secretTriggerOut)
	ct := ctconf.DefaultTemplateConfig()
	ct.Contents = &contents
	ct.Destination = &dest
	empty := ""
	ct.Source = &empty
	if !config.ClientConfig.TemplateConfig.DisableSandbox {
		ct.SandboxPath = &config.TaskDir
	}
	ct.Finalize()
	return ct, nil
}

// secretTriggerContent returns what the n-th write puts into the trigger
// file. consul-template notices a change of a file by its size and its
// modification time, read every two seconds. Two writes can fall into one
// tick of the file system clock, so the size must tell them apart: the
// number has a fixed width and every second write has one byte more. The
// file is created with one byte, so the first write differs from it too.
func secretTriggerContent(n uint64) []byte {
	content := fmt.Sprintf("%020d", n)
	if n%2 == 1 {
		content += "\n"
	}
	return []byte(content)
}

// relaySecretChanges rewrites the trigger file whenever a secret of a
// norcaSecret call changed.
func (tm *TaskTemplateManager) relaySecretChanges() {
	// The writes of this task: a counter of the process would give a task
	// every second or third number, and two of its writes the same size.
	var n uint64
	for {
		select {
		case <-tm.shutdownCh:
			return
		case <-tm.config.Secrets.Changes():
			n++
			_ = tm.writeSecretTrigger(n)
		}
	}
}

func (tm *TaskTemplateManager) writeSecretTrigger(n uint64) error {
	private, err := openTriggerDir(tm.secretTrigger)
	if err != nil {
		return err
	}
	defer private.Close()
	return private.WriteFile(secretTriggerFile, secretTriggerContent(n), 0o600, taskfs.NoOwner)
}

// openTriggerDir opens the private directory of the task, <task>/private, for the
// trigger file in it. The directory of the task is one that the task may write.
func openTriggerDir(trigger string) (*taskfs.Dir, error) {
	private := filepath.Dir(trigger)
	return taskfs.MkdirAll(taskfs.AllocDirOf(private), private, 0o700)
}

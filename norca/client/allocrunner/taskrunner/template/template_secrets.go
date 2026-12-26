// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package template

import (
	"errors"
	"io"
	"os"
	"strings"

	"github.com/bacanoo-io/norca/norca/client/taskenv"
)

// The norcaSecret template function (Norca, norca-doc content/docs/design/secrets-plan.md,
// "Delivery to tasks"). The function is an external function of
// consul-template served by the task's secrets.TemplateSource. A change of a
// secret renders the templates again through the trigger (template_trigger.go).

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
)

// usesTriggeredFunc reports whether a template calls norcaSecret, the Vault
// secret function when the source serves it, or the client's own file function,
// from its embedded data or its source file. A false positive only adds the
// trigger template, so a source that can't be read counts as one that calls it.
func usesTriggeredFunc(config *TaskTemplateManagerConfig) bool {
	var names []string
	if config.Secrets != nil {
		names = append(names, strings.ToLower(secretTemplateFunc), strings.ToLower(secretTemplateFuncAlias))
	}
	if config.Secrets.ServesVault() {
		// "secret" is part of both names too.
		names = []string{vaultSecretTemplateFunc}
	}
	if !config.ClientConfig.TemplateConfig.DisableSandbox {
		names = append(names, fileTemplateFunc)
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

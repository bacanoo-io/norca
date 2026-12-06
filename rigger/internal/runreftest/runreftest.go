// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package runreftest renders the text the runtime references of package
// runref resolve to in a task template, as the client of Norca renders it,
// for tests. The functions of the template are stand-ins of the same shapes
// as those of the client (consul-template, and norcaSecret of Norca): env,
// norcaSecret, nomadVar, nomadService, and the filters and conditions the
// references use.
package runreftest

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"text/template"
)

// VarItem is an item of a Norca Variable as the template sees it.
type VarItem struct {
	Key, Value string
}

// VarItems are the items of a Variable by key.
type VarItems map[string]VarItem

// Service is one registration of a service.
type Service struct {
	Address    string
	Port       int
	AllocID    string
	Datacenter string
	Tags       []string
}

// Data is what the node and the cluster hold when the template renders.
type Data struct {
	// Env is the environment of the task, the node attributes too.
	Env map[string]string
	// Secrets are the items of the secrets by path. A path that is not
	// here fails the lookup, as the secret store does.
	Secrets map[string]map[string]string
	// Variables are the items of the Variables by path. A path that is not
	// here gives nil, as the client gives before the Variable is read.
	Variables map[string]map[string]string
	// Services are the registrations of the services by name.
	Services map[string][]Service
	// LeftDelim and RightDelim are the delimiters of the template; empty
	// for {{ and }}.
	LeftDelim, RightDelim string
}

// errSecret is the error of a secret the store does not have.
var errSecret = errors.New("no such secret")

// Execute renders text as a task template with the data of d.
func Execute(text string, d Data) (string, error) {
	t := template.New("task").Delims(d.LeftDelim, d.RightDelim).Option("missingkey=zero").Funcs(d.funcs())

	t, err := t.Parse(text)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	if err := t.Execute(&b, nil); err != nil {
		return "", err
	}

	return b.String(), nil
}

func (d Data) funcs() template.FuncMap {
	secret := func(path string) (map[string]string, error) {
		items, ok := d.Secrets[path]
		if !ok {
			return nil, errSecret
		}

		return items, nil
	}

	return template.FuncMap{
		"env":         func(name string) string { return d.Env[name] },
		"norcaSecret": secret,
		"nomadSecret": secret,
		"nomadVar": func(path string) *VarItems {
			items, ok := d.Variables[path]
			if !ok {
				return nil
			}

			out := VarItems{}
			for k, v := range items {
				out[k] = VarItem{Key: k, Value: v}
			}

			return &out
		},
		"nomadService": func(name string) []Service { return d.Services[name] },
		"trimSpace":    strings.TrimSpace,
		"replaceAll":   func(from, to, s string) string { return strings.ReplaceAll(s, from, to) },
		"trimPrefix":   func(prefix, s string) string { return strings.TrimPrefix(s, prefix) },
		"trimSuffix":   func(suffix, s string) string { return strings.TrimSuffix(s, suffix) },
		"toJSON": func(v any) (string, error) {
			data, err := json.Marshal(v)

			return string(data), err
		},
		"sprig_fail": func(msg string) (string, error) { return "", errors.New(msg) },
		// regexMatch and contains take their arguments in the order of
		// consul-template: contains "x" .Tags is .Tags | contains "x".
		"regexMatch": regexp.MatchString,
		"contains":   func(v string, l []string) bool { return slices.Contains(l, v) },
	}
}

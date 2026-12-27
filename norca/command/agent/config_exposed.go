// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// secretKeys are the settings of the configuration whose value is a secret, or whose
// values are, for a map.
var secretKeys = []string{
	"client.consul_compat.anonymous_token",
	"client.consul_compat.kv.nats.password",
	"client.consul_compat.kv.nats.token",
	"client.dns.token",
	"consul.auth",
	"consul.token",
	"server.backup.destination.secret_key",
	"server.backup.destination.session_token",
	"server.encrypt",
	"telemetry.otlp.headers",
	"telemetry.otlp.logs.headers",
	"telemetry.otlp.metrics.headers",
	"telemetry.otlp.traces.headers",
	"vault.token",
}

// exposedSecrets returns a warning for each file of the configuration that has a secret in
// it, that everyone on the node can read, and that is not hidden from tasks, because its
// directory is one that others share. It names the settings, but not their values.
func exposedSecrets(files []string, shared func(dir string) bool) []string {
	var out []string
	for _, file := range files {
		file, err := filepath.Abs(file)
		if err != nil {
			continue
		}
		// The mode and the place that count are those of the file, and not of a link to it.
		file, err = filepath.EvalSymlinks(file)
		if err != nil || !shared(filepath.Dir(file)) || !readableByAll(file) {
			continue
		}
		c, err := ParseConfigFile(file)
		if err != nil {
			continue // changed since it was loaded
		}
		if keys := configSecrets(c); len(keys) > 0 {
			out = append(out, fmt.Sprintf("Everyone on this node can read %s, and so can tasks, and it has secrets: %s. "+
				"Other programs use its directory %s too, so it is not hidden from tasks. Take the right to read it from others (chmod o-r), "+
				"or move it to a directory of its own, as /etc/norca.d.", file, strings.Join(keys, ", "), filepath.Dir(file)))
		}
	}
	return out
}

// readableByAll returns whether each user of the node can read a file, by its mode and
// those of the directories above it.
func readableByAll(file string) bool {
	info, err := os.Stat(file)
	if err != nil || info.Mode()&0o004 == 0 {
		return false
	}
	for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil || info.Mode()&0o001 == 0 {
			return false
		}
		if dir == filepath.Dir(dir) {
			return true
		}
	}
}

// configSecrets returns the settings of a configuration that have a secret, sorted: those
// of secretKeys, addresses with credentials, and what the free settings, as those of
// plugins, have under a name that says so. It is a best effort for the free ones, as
// nothing says what they mean.
func configSecrets(c *Config) []string {
	var out []string
	add := func(path string) {
		if path = strings.TrimPrefix(path, "."); !slices.Contains(out, path) {
			out = append(out, path)
		}
	}

	var walk func(path, name string, v reflect.Value)
	walk = func(path, name string, v reflect.Value) {
		listed := slices.Contains(secretKeys, strings.TrimPrefix(path, "."))
		switch v.Kind() {
		case reflect.Pointer, reflect.Interface:
			if !v.IsNil() {
				walk(path, name, v.Elem())
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if setting, ok := settingName(v.Type().Field(i)); ok {
					walk(path+setting, "", v.Field(i))
				}
			}
		case reflect.Map:
			for _, key := range v.MapKeys() {
				if at := path + "." + key.String(); listed {
					add(at)
				} else {
					walk(at, key.String(), v.MapIndex(key))
				}
			}
		case reflect.Slice:
			option := ""
			for i := range v.Len() {
				elem := v.Index(i)
				walk(path, name, elem)
				if elem.Kind() != reflect.String {
					continue
				}
				// A list can have settings of its own: the arguments of a plugin, and the
				// parts of an address that asks a cloud for the servers.
				for _, field := range strings.Fields(elem.String()) {
					key, value, found := strings.Cut(field, "=")
					switch {
					case found && isSecretSetting(key, value), !found && isSecretSetting(option, field):
						add(path)
					}
					option = ""
					if !found && strings.HasPrefix(field, "-") {
						option = field
					}
				}
			}
		case reflect.String:
			if s := v.String(); s != "" && (listed || isSecretSetting(name, s) || hasCredentials(s)) {
				add(path)
			}
		}
	}
	walk("", "", reflect.ValueOf(c))
	slices.Sort(out)
	return out
}

// settingName returns the name of a field in the configuration, with a dot before it. The
// settings of a squashed struct are those of the one around it.
func settingName(field reflect.StructField) (string, bool) {
	name, option, _ := strings.Cut(field.Tag.Get("hcl"), ",")
	switch {
	case option == "squash":
		return "", true
	case name == "" || name == "-":
		return "", false
	}
	return "." + name, true
}

// isSecretSetting returns whether a free setting has a secret: its name says so, and the
// value is neither a file with it nor a switch or a time.
func isSecretSetting(name, value string) bool {
	name = name[strings.LastIndex(name, ".")+1:] // docker.auth.helper
	if value == "" || !isSecretName(name) || isFileName(name) || filepath.IsAbs(value) {
		return false
	}
	if _, err := strconv.ParseBool(value); err == nil {
		return false
	}
	_, err := time.ParseDuration(value)
	return err != nil
}

// isFileName returns whether the name of a setting says that its value is a path.
func isFileName(name string) bool {
	name = strings.ReplaceAll(name, "-", "_")
	return strings.HasSuffix(name, "_file") || strings.HasSuffix(name, "_path") || strings.HasSuffix(name, "_dir")
}

// hasCredentials returns whether a value is an address with a password or a token in it. A
// user alone is one ("nats://token@host"), but not for ssh or in a mail address.
func hasCredentials(s string) bool {
	for _, address := range strings.Split(s, ",") {
		address = strings.TrimSpace(address)
		scheme, _, found := strings.Cut(address, "://")
		if !found {
			address = "x://" + address // user:password@host:4222
		}
		u, err := url.Parse(address)
		if err != nil {
			continue
		}
		if u.User != nil {
			if _, password := u.User.Password(); password || found && !strings.HasSuffix(scheme, "ssh") {
				return true
			}
		}
		for name, values := range u.Query() {
			if slices.ContainsFunc(values, func(value string) bool { return isSecretSetting(name, value) }) {
				return true
			}
		}
	}
	return false
}

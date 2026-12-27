// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// maxSeccompProfile is the largest size of a seccomp profile. That of Docker has 15 KiB.
const maxSeccompProfile = 1 << 20

// securityOpts returns the security options of the task as the Docker daemon takes them:
// with the content of a seccomp profile in the place of its path, which the command line
// of Docker does as well. An option that takes a protection of the container away, and a
// profile that the operator does not list, need the permission for privileged containers.
func (c *DriverConfig) securityOpts(task *drivers.TaskConfig, opts []string) ([]string, error) {
	var out []string
	for _, opt := range opts {
		key, value, ok := strings.Cut(opt, "=")
		if !ok {
			key, value, ok = strings.Cut(opt, ":")
		}
		if !ok && opt != "no-new-privileges" {
			return nil, fmt.Errorf("invalid security_opt: %q", opt)
		}
		off := strings.TrimSpace(value)
		if (strings.EqualFold(off, "unconfined") || (key == "label" && strings.EqualFold(off, "disable"))) && !c.AllowPrivileged {
			return nil, fmt.Errorf("security_opt %q takes a protection of the container away; the docker plugin allows it only with allow_privileged = true", opt)
		}
		// builtin is the profile that comes with Docker
		if key == "seccomp" && value != "unconfined" && value != "builtin" {
			profile, err := c.seccompProfile(task, value)
			if err != nil {
				return nil, err
			}
			opt = "seccomp=" + profile
		}
		out = append(out, opt)
	}
	return out, nil
}

// seccompProfile returns the profile that is given itself, or by its path: relative to
// the directory of the task, or on the host. The driver does not judge what a profile
// allows, so the operator lists those that a job may bring.
func (c *DriverConfig) seccompProfile(task *drivers.TaskConfig, value string) (string, error) {
	content, name := []byte(value), "in the job"
	inline := strings.HasPrefix(strings.TrimSpace(value), "{")
	if !inline {
		name = value
	}
	if !c.AllowPrivileged && !c.allowsSeccompProfile(value) {
		return "", fmt.Errorf("seccomp profile (%s) is not allowed: the docker plugin needs its path on the host in allow_seccomp_profiles, or allow_privileged = true", name)
	}
	if !inline {
		f, err := c.openSeccompProfile(task, value)
		if err != nil {
			return "", fmt.Errorf("opening seccomp profile (%s) failed: %w", name, err)
		}
		defer f.Close()
		content, err = io.ReadAll(io.LimitReader(f, maxSeccompProfile+1))
		if err != nil {
			return "", fmt.Errorf("reading seccomp profile (%s) failed: %w", name, err)
		}
	}
	if len(content) > maxSeccompProfile {
		return "", fmt.Errorf("seccomp profile (%s) is larger than %d bytes", name, maxSeccompProfile)
	}
	var out bytes.Buffer
	if json.Compact(&out, content) != nil {
		// The error of the parser has a part of the file in it
		return "", fmt.Errorf("seccomp profile (%s) is not valid JSON", name)
	}
	return out.String(), nil
}

func (c *DriverConfig) openSeccompProfile(task *drivers.TaskConfig, value string) (*os.File, error) {
	if c.allowsSeccompProfile(value) {
		return openListedProfile(task, filepath.Clean(value))
	}
	taskDir := task.TaskDir()
	path := expandPath(taskDir.Dir, value)
	for _, dir := range []string{taskDir.Dir, taskDir.SharedAllocDir} {
		if isParentPath(dir, path) {
			return taskfs.OpenInside(dir, path)
		}
	}
	if isParentPath(task.AllocDir, path) {
		return nil, errors.New("it belongs to another task of the allocation")
	}
	if !c.Volumes.Enabled {
		return nil, errors.New("volumes are not enabled; only a profile in the directory of the task, in the shared one or in the job itself can be used")
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	return taskfs.OpenInside(filepath.Dir(path), path)
}

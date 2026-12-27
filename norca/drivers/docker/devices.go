// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"fmt"
	"path/filepath"
	"strings"
)

// validateAllowDevices checks the paths of allow_devices. A form that the driver does
// not know, such as a pattern or that of docker run with the path in the container,
// would never allow anything, or not what is meant.
func validateAllowDevices(paths []string) error {
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("allow_devices: %q is not an absolute path", path)
		}
		if clean := filepath.Clean(path); clean != strings.TrimSuffix(path, "/") && clean != path {
			return fmt.Errorf("allow_devices: %q is not a plain path, write %q", path, clean)
		}
		_, mode, colon := cutLast(path, ":")
		if strings.ContainsAny(path, "*?[]") || strings.Contains(path, ":/") || (colon && validateCgroupPermission(mode)) {
			return fmt.Errorf("allow_devices: %q is not the path of a device or of a directory; there are no patterns, and no path in the container or permissions", path)
		}
	}
	return nil
}

func cutLast(s, sep string) (before, after string, found bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}

// allowedDevice returns the path of the device that a job may have for its hostPath.
// A device of the host can be as good as the host itself, so the operator names those
// that jobs get. Both the path and where it leads to must be allowed.
func (c *DriverConfig) allowedDevice(hostPath string) (string, error) {
	if c.AllowPrivileged {
		return hostPath, nil
	}
	refused := fmt.Errorf("device %q is not allowed: the docker plugin needs it in allow_devices, or allow_privileged = true", hostPath)
	path := filepath.Clean(hostPath)
	if !filepath.IsAbs(path) || !belowAny(c.AllowDevices, path) {
		return "", refused
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("%w: %w", refused, err)
	}
	// The operator may name a device by a link, as in /dev/serial/by-id. In a directory
	// only what lies there is allowed.
	allowed := c.AllowDevices
	for _, p := range c.AllowDevices {
		if target, err := filepath.EvalSymlinks(p); err == nil {
			allowed = append(allowed[:len(allowed):len(allowed)], target)
		}
	}
	if !belowAny(allowed, resolved) {
		return "", fmt.Errorf("%w: it leads to %s", refused, resolved)
	}
	return resolved, nil
}

func belowAny(dirs []string, path string) bool {
	for _, dir := range dirs {
		if rel, err := filepath.Rel(dir, path); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

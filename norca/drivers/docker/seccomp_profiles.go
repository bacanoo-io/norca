// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// validateAllowSeccompProfiles checks the paths of allow_seccomp_profiles: a job gets the
// profile only with the very path of an entry, so one in another form would allow nothing.
func validateAllowSeccompProfiles(paths []string) error {
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("allow_seccomp_profiles: %q is not an absolute path", path)
		}
		if strings.ContainsAny(path, "*?[]") {
			return fmt.Errorf("allow_seccomp_profiles: %q is not the path of one file; there are no patterns", path)
		}
		if clean := filepath.Clean(path); clean != path {
			return fmt.Errorf("allow_seccomp_profiles: %q is not the plain path of a file, write %q", path, clean)
		}
	}
	return nil
}

// allowsSeccompProfile tells whether the operator lists the profile that a job names.
func (c *DriverConfig) allowsSeccompProfile(value string) bool {
	return filepath.IsAbs(value) && slices.Contains(c.AllowSeccompProfiles, filepath.Clean(value))
}

// openListedProfile opens a profile of allow_seccomp_profiles. What the operator has
// allowed is the content, so a file that a job could change or exchange does not count.
// The root of a container writes as root into the directories of the allocations.
func openListedProfile(task *drivers.TaskConfig, path string) (*os.File, error) {
	if isParentPath(filepath.Dir(task.AllocDir), path) {
		return nil, errors.New("it is in the directory of an allocation, where jobs write")
	}
	if err := checkOnlyRootWrites(path); err != nil {
		return nil, err
	}
	return taskfs.OpenInside(filepath.Dir(path), path)
}

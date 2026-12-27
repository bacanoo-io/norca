// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	docker "github.com/fsouza/go-dockerclient"
)

// logDriverName is the form of the name of a log driver: one of Docker, or a plugin, which
// has the name of an image.
var logDriverName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:-]*$`)

// validateAllowLogDrivers checks the names of allow_log_drivers. Which drivers there are
// depends on the plugins of the Docker daemon, so only the form is checked.
func validateAllowLogDrivers(names []string) error {
	for _, name := range names {
		if !logDriverName.MatchString(name) {
			return fmt.Errorf("allow_log_drivers: %q is not the name of a log driver; there are no patterns", name)
		}
	}
	return nil
}

// logConfig returns the log driver of a container with its options: those of the job, or
// those of the plugin when the job has none. The Docker daemon itself connects to where the
// options say, so the operator can list the drivers that a job may choose. The driver of
// the plugin is the choice of the operator and needs no entry.
func (c *DriverConfig) logConfig(job DockerLogging) (docker.LogConfig, error) {
	name := job.Type
	if name == "" {
		name = job.Driver
	}
	if name == "" && len(job.Config) == 0 {
		return docker.LogConfig{Type: c.Logging.Type, Config: c.Logging.Config}, nil
	}
	if len(c.AllowLogDrivers) > 0 && !slices.Contains(c.AllowLogDrivers, name) {
		what := fmt.Sprintf("log driver %q is not allowed", name)
		if name == "" {
			// They would go to the default driver of the daemon, which is not known here
			what = "logging has options without the type of the log driver"
		}
		return docker.LogConfig{}, fmt.Errorf("%s: allow_log_drivers of the docker plugin has %s", what, strings.Join(c.AllowLogDrivers, ", "))
	}
	return docker.LogConfig{Type: name, Config: job.Config}, nil
}

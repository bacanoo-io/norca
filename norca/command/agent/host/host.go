// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package host

import (
	"os"
	"strings"
	"time"

	"github.com/hashicorp/go-set"
)

type HostData struct {
	OS         string
	Network    []map[string]string
	ResolvConf string
	Hosts      string

	// Environment has the names of the environment variables of the agent. The
	// values are replaced by "<redacted>", except those of envShown.
	Environment map[string]string

	Disk map[string]DiskUsage
}

type DiskUsage struct {
	DiskMB int64
	UsedMB int64
}

// diskUsageTimeout is how long the host data waits for the usage of the disks.
const diskUsageTimeout = 5 * time.Second

func MakeHostData() (*HostData, error) {
	return &HostData{
		OS:          uname(),
		Network:     network(),
		ResolvConf:  resolvConf(),
		Hosts:       etcHosts(),
		Environment: environment(),
		Disk:        diskUsages(mountedPaths(), diskUsageTimeout, diskUsage),
	}, nil
}

// diskUsages returns the usage of the disks mounted at paths, without those that
// have none and those that do not answer in time: a mount of a file server that is
// gone may never do that, and the goroutine that asks stays until it does.
func diskUsages(paths []string, timeout time.Duration, usage func(string) (DiskUsage, error)) map[string]DiskUsage {
	type result struct {
		path string
		du   DiskUsage
		err  error
	}
	results := make(chan result, len(paths))
	for _, path := range paths {
		go func() {
			du, err := usage(path)
			results <- result{path, du, err}
		}()
	}

	disks := make(map[string]DiskUsage)
	limit := time.NewTimer(timeout)
	defer limit.Stop()
	for range paths {
		select {
		case r := <-results:
			if r.err == nil {
				disks[r.path] = r.du
			}
		case <-limit.C:
			return disks
		}
	}
	return disks
}

// diskUsage calculates the DiskUsage
func diskUsage(path string) (du DiskUsage, err error) {
	s, err := makeDf(path)
	if err != nil {
		return du, err
	}

	disk := float64(s.total())
	// Bavail is blocks available to unprivileged users, Bfree includes reserved blocks
	free := float64(s.available())
	used := disk - free
	mb := float64(1048576)

	disk = disk / mb
	used = used / mb

	du.DiskMB = int64(disk)
	du.UsedMB = int64(used)
	return du, nil
}

// envShown are the environment variables whose values are shown: they change
// how the agent runs, and none of them is a place for a credential. Any other
// value may be one, whatever its name is (a proxy URL has a password), and the
// host data ends up in debug archives that are passed on.
var envShown = set.From([]string{
	"GODEBUG", "GOGC", "GOMAXPROCS", "GOMEMLIMIT",
	"HOME", "LANG", "PATH", "TZ",
	"SSL_CERT_DIR", "SSL_CERT_FILE",
})

// environment returns the names of the variables of the process environment,
// with the values of those in envShown.
func environment() map[string]string {
	env := make(map[string]string)

	for _, e := range os.Environ() {
		k, v, _ := strings.Cut(e, "=")
		if !envShown.Contains(strings.ToUpper(k)) { // "Path" on Windows
			v = "<redacted>"
		}
		env[k] = v
	}
	return env
}

// DefaultEnvDenyList is the default set of environment variables that are
// filtered when passing the environment variables of the host to the task.
//
// Update https://www.nomadproject.io/docs/configuration/client#env-denylist
// whenever this is changed.
var DefaultEnvDenyList = []string{
	"CONSUL_TOKEN",
	"CONSUL_HTTP_TOKEN",
	"VAULT_TOKEN",
	"NORCA_LICENSE",
	"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
	"GOOGLE_APPLICATION_CREDENTIALS",
}

// slurp returns the file contents as a string, returning an error string
func slurp(path string) string {
	bs, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}

	return string(bs)
}

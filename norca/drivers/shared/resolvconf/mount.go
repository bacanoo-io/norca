// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package resolvconf

import (
	"io"
	"os"
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/docker/docker/libnetwork/resolvconf"
	"github.com/docker/docker/libnetwork/types"
)

func GenerateDNSMount(taskDir string, conf *drivers.DNSConfig) (*drivers.MountConfig, error) {
	var nSearches, nServers, nOptions int
	path := filepath.Join(taskDir, "resolv.conf")
	mount := &drivers.MountConfig{
		TaskPath:        "/etc/resolv.conf",
		HostPath:        path,
		Readonly:        true,
		PropagationMode: "private",
	}
	if conf != nil {
		nServers = len(conf.Servers)
		nSearches = len(conf.Searches)
		nOptions = len(conf.Options)
	}

	// Use system dns if no configuration is given
	if nServers == 0 && nSearches == 0 && nOptions == 0 {
		if err := copySystemDNS(path); err != nil {
			return nil, err
		}

		return mount, nil
	}

	currRC, err := resolvconf.Get()
	if err != nil {
		return nil, err
	}

	var (
		dnsList        = resolvconf.GetNameservers(currRC.Content, types.IP)
		dnsSearchList  = resolvconf.GetSearchDomains(currRC.Content)
		dnsOptionsList = resolvconf.GetOptions(currRC.Content)
	)
	if nServers > 0 {
		dnsList = conf.Servers
	}
	if nSearches > 0 {
		dnsSearchList = conf.Searches
	}
	if nOptions > 0 {
		dnsOptionsList = conf.Options
	}

	// Build writes to a path only, so it does not write to the directory of the task,
	// where that could be a link (Norca).
	tmp, err := os.CreateTemp(filepath.Dir(taskDir), ".resolv-conf-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	file, err := resolvconf.Build(tmp.Name(), dnsList, dnsSearchList, dnsOptionsList)
	if err != nil {
		return nil, err
	}
	if err := writeTaskFile(path, file.Content); err != nil {
		return nil, err
	}

	return mount, nil
}

// writeTaskFile makes the file path in the directory of the task anew.
func writeTaskFile(path string, content []byte) error {
	return taskfs.WriteFile(filepath.Dir(filepath.Dir(path)), path, content, 0644)
}

func copySystemDNS(filePath string) error {
	in, err := os.Open(resolvconf.Path())
	if err != nil {
		return err
	}
	defer func() {
		_ = in.Close()
	}()

	content, err := io.ReadAll(in)
	if err != nil {
		return err
	}

	return writeTaskFile(filePath, content)
}

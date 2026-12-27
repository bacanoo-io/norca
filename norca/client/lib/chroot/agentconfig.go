// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package chroot

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// sharedDirs are the directories of a node that programs of all kinds use, where the
// configuration of the agent can be one file of many. What is below them is not shared.
var sharedDirs = []string{
	"/", "/etc", "/etc/opt", "/home", "/media", "/mnt", "/opt", "/root", "/run", "/srv", "/tmp", "/usr/local/etc",
	"/var", "/var/cache", "/var/lib", "/var/local", "/var/opt", "/var/tmp",
}

// sharedTrees are shared with all that is below them: programs, libraries, certificates,
// and what the dynamic linker and the lookup of users and names read.
var sharedTrees = []string{
	"/bin", "/boot", "/dev", "/gnu", "/lib", "/lib32", "/lib64", "/libx32", "/nix", "/proc", "/sbin", "/sys", "/usr",
	"/run/resolvconf", "/run/systemd",
	"/etc/X11", "/etc/alternatives", "/etc/ca-certificates", "/etc/conf.d", "/etc/crypto-policies", "/etc/dbus-1",
	"/etc/default", "/etc/fonts", "/etc/gnutls", "/etc/gss", "/etc/init.d", "/etc/ld.so.conf.d", "/etc/ldap",
	"/etc/openldap", "/etc/pam.d", "/etc/pkcs11", "/etc/pki", "/etc/profile.d", "/etc/resolvconf", "/etc/sasl2",
	"/etc/security", "/etc/selinux", "/etc/skel", "/etc/ssh", "/etc/ssl", "/etc/static", "/etc/sysconfig",
	"/etc/systemd", "/etc/terminfo", "/etc/xdg",
}

// Shared returns whether others than the agent use a directory of the node, which has no
// links in its path. Such a directory is not hidden from a task when the configuration of
// the agent is in it: the task would not find its users, certificates or libraries.
func Shared(dir string) bool {
	if slices.Contains(sharedDirs, dir) || filepath.Dir(dir) == "/home" {
		return true
	}
	if isBelow("/usr/local/etc", dir) {
		return false
	}
	return slices.ContainsFunc(sharedTrees, func(tree string) bool { return isBelow(tree, dir) })
}

// hiddenPaths returns what no task may see of the files and directories that the agent has
// its configuration from: the files as they are without links, and the directories to hide,
// which are where the agent finds a file and where a link there leads to.
func hiddenPaths(agentConfig []string) (files, dirs []string, err error) {
	add := func(dir string) {
		if !Shared(dir) && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	for _, path := range agentConfig {
		dir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		target, err := filepath.EvalSymlinks(path)
		if errors.Is(err, fs.ErrNotExist) {
			add(dir) // where the agent looks for it again
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		info, err := os.Stat(target)
		if err != nil {
			return nil, nil, err
		}
		if info.IsDir() {
			add(target)
			continue
		}
		files = append(files, target)
		add(dir)
		add(filepath.Dir(target))
	}
	return files, dirs, nil
}

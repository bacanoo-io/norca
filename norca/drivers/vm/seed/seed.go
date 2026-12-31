// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package seed writes the seed disk of a VM: the small disk from which cloud-init
// in the guest takes its settings (the source NoCloud), with the environment and
// the files of the task.
//
// It is an ISO 9660 disk with the label "cidata" and five files. user-data is that of
// the user, as it is. meta-data has the ID of the instance and the name of the host,
// network-config the cards. norca.tar has what Norca brings: env, local/ and
// secrets/. vendor-data is a script that puts the tar into /etc/norca, at each start
// of the guest, so a file that changed comes into the guest with its next start.
//
// The disk has the secrets of the task. Nothing here writes a part of it to a log or
// into an error.
package seed

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/netip"
	"path"
	"slices"
	"time"
)

// GuestDir is the directory in the guest with the files of the task: env, local/
// and secrets/. The runtime owns it, and writes it new at each start.
const GuestDir = "/etc/norca"

const (
	volumeLabel = "cidata" // cloud-init looks for it
	localDir    = "local"
	secretsDir  = "secrets"
	envName     = "env"
	tarName     = "norca.tar"
)

// diskTime is the time of all files, so that the same content gives the same disk.
// It is the first one that every format here can have.
var diskTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// Content is what a guest gets.
type Content struct {
	// InstanceID says to cloud-init which machine this is. With another one it does
	// its first start again.
	InstanceID string
	Hostname   string
	Cards      []CardConfig

	// Env is written to /etc/norca/env. EnvLeftOut names what cannot be there, and
	// CheckEnv says if it is too large.
	Env map[string]string

	// Files go to the paths that they have here, below /etc/norca.
	Files []File

	// UserData is for cloud-init and can be empty.
	UserData []byte
}

// CardConfig is a network card, which gets its IPv4 address by DHCP.
type CardConfig struct {
	Name string // in the guest, at most 15 characters
	MAC  string
	// Primary is a card that the start of the guest waits for.
	Primary bool

	// IPv6 are its addresses, because nothing in the network tells the guest them, and
	// IPv6Gateway is its router, or the zero Addr. The router can be outside of these networks.
	IPv6        []netip.Prefix
	IPv6Gateway netip.Addr
}

// File is a file or, with fs.ModeDir, an empty directory. The directories on the
// way to a file need no entry of their own.
type File struct {
	Path string // below "local/" or "secrets/", with slashes
	Mode fs.FileMode
	Data []byte
}

// Write writes the seed disk. The same content gives the same bytes, whatever the
// order of the files is. Content that a guest could not use is an error, before
// anything is written.
//
// In the guest all files belong to root, and nobody else can write them. Only root
// can read env and secrets/.
func Write(w io.Writer, c *Content) error {
	files, err := diskFiles(c)
	if err != nil {
		return fmt.Errorf("seed disk: %w", err)
	}
	if err := writeISO(w, volumeLabel, files); err != nil {
		return fmt.Errorf("seed disk: %w", err)
	}
	return nil
}

func diskFiles(c *Content) ([]isoFile, error) {
	if err := errors.Join(CheckUserData(c.UserData), CheckEnv(c.Env)); err != nil {
		return nil, err
	}
	userData := c.UserData
	if len(bytes.TrimSpace(userData)) == 0 {
		// cloud-init does not know what an empty file is, and can warn about it.
		userData = []byte("#cloud-config\n{}\n")
	}
	meta, err := metaData(c)
	if err != nil {
		return nil, err
	}
	network, err := networkConfig(c.Cards)
	if err != nil {
		return nil, err
	}
	archive, err := taskTar(c)
	if err != nil {
		return nil, err
	}
	return []isoFile{
		{"meta-data", "META_DAT.;1", meta},
		{"network-config", "NETWORK_.;1", network},
		{tarName, "NORCA.TAR;1", archive},
		{"user-data", "USER_DAT.;1", userData},
		{"vendor-data", "VENDOR_D.;1", bootScript(GuestDir, "/run")},
	}, nil
}

// taskTar returns the tar with env, local/ and secrets/.
func taskTar(c *Content) ([]byte, error) {
	entries, size, err := tarEntries(c)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Grow(size + (2*len(entries)+20)*512)
	w := tar.NewWriter(&buf)
	for _, p := range slices.Sorted(maps.Keys(entries)) {
		f := entries[p]
		h := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     p,
			Size:     int64(len(f.Data)),
			// A task that can write everywhere on the host must not make a file that
			// every user of the guest can change.
			Mode:    int64(f.Mode.Perm() &^ 0o022),
			ModTime: diskTime,
			// This format has names of any length and with any bytes, and the tar of
			// busybox can read them. It does not know those of PAX.
			Format: tar.FormatGNU,
		}
		if f.Mode.IsDir() {
			h.Typeflag, h.Name = tar.TypeDir, p+"/"
		}
		if err := w.WriteHeader(h); err != nil {
			return nil, fmt.Errorf("%q: %w", p, err)
		}
		if _, err := w.Write(f.Data); err != nil {
			return nil, fmt.Errorf("%q: %w", p, err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// tarEntries returns what goes into the tar by its path, with the directories on the
// way to the files, and the size of all files.
func tarEntries(c *Content) (map[string]File, int, error) {
	if len(c.Files) > maxEntries {
		return nil, 0, errTooMany
	}
	entries := map[string]File{
		envName:    {Mode: 0o600, Data: envFile(c.Env)},
		localDir:   {Mode: fs.ModeDir | 0o755},
		secretsDir: {Mode: fs.ModeDir | 0o700},
	}
	size := len(c.UserData) // mostly a file of the task too
	for _, f := range c.Files {
		if err := checkPath(f.Path); err != nil {
			return nil, 0, err
		}
		if !f.Mode.IsRegular() && !f.Mode.IsDir() {
			return nil, 0, fmt.Errorf("%q is neither a file nor a directory", f.Path)
		}
		if _, ok := entries[f.Path]; ok {
			return nil, 0, fmt.Errorf("%q is there twice", f.Path)
		}
		entries[f.Path] = f
		if size += len(f.Data); size > MaxFiles {
			return nil, 0, errTooMuch
		}
	}
	for _, f := range c.Files {
		for dir := path.Dir(f.Path); dir != "."; dir = path.Dir(dir) {
			switch above, ok := entries[dir]; {
			case !ok:
				entries[dir] = File{Mode: fs.ModeDir | 0o755}
			case !above.Mode.IsDir():
				return nil, 0, fmt.Errorf("%q is a file and a directory", dir)
			}
		}
	}
	return entries, size + len(entries[envName].Data), nil
}

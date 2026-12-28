// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mtlsproxy

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sort"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/helper/users"
	"github.com/hashicorp/go-hclog"
)

// Writer writes configuration files into a directory. A file is only
// replaced when its content changes, and always atomically (written next to
// it and renamed into place), which is what makes Envoy reload it. With
// PruneEndpoints, EDS files that are no longer part of the configuration are
// removed after the clusters referring to them are gone.
type Writer struct {
	// Dir is the configuration directory on the client.
	Dir string

	// AllocDir is the directory of the allocation, above Dir. The task can
	// change everything below it, so no link there is followed (taskfs).
	// Empty means that Dir belongs to the client.
	AllocDir string

	// User owns the files, like the other files of the secrets directory.
	User string

	// Logger may be nil.
	Logger hclog.Logger

	// PruneEndpoints removes the EDS and upstream SDS files (IsEndpointsFile)
	// that a write doesn't include. Only a directory the writer owns may be
	// pruned: the sidecar runner sets it for the Envoy configuration
	// directory; the RBAC file shares the mtls directory with files of the
	// job and leaves them alone.
	PruneEndpoints bool

	written map[string][]byte
}

// writeOrder returns the rank of a file in a write: the secrets and
// endpoints a cluster or listener refers to are written first, then the
// clusters, then the listeners referring to them.
func writeOrder(name string) int {
	switch name {
	case CertSecretFile, TrustSecretFile:
		return 0
	case ClustersFile:
		return 2
	case ListenersFile:
		return 3
	case BootstrapFile:
		return 4
	default:
		return 1
	}
}

// Write brings the directory to files and returns whether it changed
// anything.
func (w *Writer) Write(files map[string][]byte) (bool, error) {
	if w.written == nil {
		w.written = make(map[string][]byte)
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		oi, oj := writeOrder(names[i]), writeOrder(names[j])
		if oi != oj {
			return oi < oj
		}
		return names[i] < names[j]
	})

	dir, err := openDir(w.AllocDir, w.Dir)
	if err != nil {
		return false, err
	}
	defer dir.Close()

	changed := false
	for _, name := range names {
		content := files[name]
		prev, ok := w.written[name]
		if !ok {
			// after a client restart, compare with the file on disk
			prev, _ = dir.ReadFile(name)
		}
		if prev != nil && bytes.Equal(prev, content) {
			w.written[name] = prev
			continue
		}
		if err := users.WriteFileFor(loggerOrNull(w.Logger), dir, name, content, w.User); err != nil {
			return changed, fmt.Errorf("failed to write %s: %w", name, err)
		}
		w.written[name] = content
		changed = true
	}

	if !w.PruneEndpoints {
		return changed, nil
	}
	// remove the endpoints of clusters that are gone
	entries, err := dir.ReadDir()
	if err != nil {
		return changed, err
	}
	for _, e := range entries {
		name := e.Name()
		if _, ok := files[name]; ok || !IsEndpointsFile(name) {
			continue
		}
		if err := dir.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return changed, err
		}
		delete(w.written, name)
		changed = true
	}
	return changed, nil
}

// openDir opens dir, a directory of a task below allocDir. Without allocDir it
// is one that no task writes.
func openDir(allocDir, dir string) (*taskfs.Dir, error) {
	if allocDir == "" {
		allocDir = dir
	}
	return taskfs.OpenDir(allocDir, dir)
}

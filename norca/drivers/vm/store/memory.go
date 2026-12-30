// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/bacanoo-io/norca/norca/lib/file"
)

const memoryName = "vm-pools.json"

// memory is what the agent knows about its pools from the last time, in a file beside
// its own. If the file system of a pool is not mounted, the directory of the mount is
// there and empty, and only this file says that it is not the pool.
type memory struct {
	path string

	mu    sync.Mutex
	pools map[string]knownPool // by the path that the operator gave
}

type knownPool struct {
	ID    string `json:"id"`    // that is in the marker too
	Mount bool   `json:"mount"` // the path was a mount of its own
}

func readMemory(dir string) (*memory, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("the directory for the state of the agent, %q, is not a full path", dir)
	}
	m := &memory{path: filepath.Join(dir, memoryName), pools: map[string]knownPool{}}
	text, err := os.ReadFile(m.path)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err == nil {
		err = json.Unmarshal(text, &m.pools)
	}
	if err == nil && m.pools == nil {
		err = errors.New("it has no pools")
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w. It says which pools are mounts. "+
			"If all of them are mounted, remove it, and it is made again", m.path, err)
	}
	return m, nil
}

func (m *memory) of(path string) (knownPool, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	known, ok := m.pools[filepath.Clean(path)]
	return known, ok
}

func (m *memory) set(path string, now knownPool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	path = filepath.Clean(path)
	before, ok := m.pools[path]
	if ok && before == now {
		return nil
	}
	m.pools[path] = now
	text, err := json.MarshalIndent(m.pools, "", "  ")
	if err == nil {
		err = file.WriteAtomicWithPerms(m.path, text, 0o700, 0o600)
	}
	if err != nil {
		if ok {
			m.pools[path] = before
		} else {
			delete(m.pools, path)
		}
		return fmt.Errorf("remembering the pool: %w", err)
	}
	return nil
}

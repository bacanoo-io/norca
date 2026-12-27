// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/lib/file"
)

// A clustered JetStream deletes the streams of its store that the cluster
// does not know, so the store of a standalone bus is never given to a
// clustered one: it is put aside first. The files below say what a store is,
// on the disk and not in memory: the server may end between any two steps.
const (
	// standaloneMarker is in every store a standalone bus was started on.
	standaloneMarker = "norca-standalone"

	// carriedOverMarker is in a store put aside once the Consul KV was copied
	// from it: only such a store is ever removed.
	carriedOverMarker = "consul-kv-carried-over"
)

// StandaloneStoreDir is where the store of a standalone bus is put when the
// bus becomes clustered. While a store that is not carried over yet has that
// name, the next one gets a number behind it (AsideStores).
func (s *Server) StandaloneStoreDir() string {
	if s.config.StoreDir == "" {
		return ""
	}
	return s.config.StoreDir + ".standalone"
}

// asideStore is a store put aside; the one with the highest number is the
// newest.
type asideStore struct {
	dir    string
	number int
}

// asideStores lists the stores put aside, the newest first.
func (s *Server) asideStores() ([]asideStore, error) {
	first := s.StandaloneStoreDir()
	if first == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(filepath.Dir(first))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("bus: listing the stores put aside: %w", err)
	}
	var out []asideStore
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), filepath.Base(first))
		if !ok || !e.IsDir() {
			continue
		}
		number := 1
		if rest != "" {
			digits, dot := strings.CutPrefix(rest, ".")
			if number, err = strconv.Atoi(digits); err != nil || !dot || number < 2 {
				continue
			}
		}
		out = append(out, asideStore{dir: filepath.Join(filepath.Dir(first), e.Name()), number: number})
	}
	slices.SortFunc(out, func(a, b asideStore) int { return b.number - a.number })
	return out, nil
}

// AsideStores returns the directories of the stores put aside whose Consul KV
// was not carried over yet, the newest first.
func (s *Server) AsideStores() ([]string, error) {
	stores, err := s.asideStores()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range stores {
		carried, err := hasMarker(a.dir, carriedOverMarker)
		if err != nil {
			return nil, err
		}
		if !carried {
			out = append(out, a.dir)
		}
	}
	return out, nil
}

// MarkCarriedOver records in a store put aside that its Consul KV is in the
// bucket of the running bus. The store is removed when the next one is put
// aside.
func MarkCarriedOver(dir string) error {
	return writeMarker(dir, carriedOverMarker)
}

// putStoreAside moves the store away when a standalone bus was started on it,
// and removes the stores put aside earlier that were carried over. The others
// stay: each may hold the only copy of its keys. No server uses the store.
func (s *Server) putStoreAside() error {
	dir := s.config.StoreDir
	if dir == "" {
		return nil
	}
	standalone, err := hasMarker(dir, standaloneMarker)
	if err != nil || !standalone {
		return err
	}
	stores, err := s.asideStores()
	if err != nil {
		return err
	}
	to := s.StandaloneStoreDir()
	number := 1
	for _, a := range stores {
		carried, err := hasMarker(a.dir, carriedOverMarker)
		if err != nil {
			return err
		}
		if carried {
			err := s.removeAsideStore(a.dir)
			if err == nil {
				continue
			}
			// It only takes room: the store gets the next name.
			s.logger.Warn("failed to remove a store of the bus that was carried over", "store", a.dir, "error", err)
		}
		number = max(number, a.number+1)
	}
	if number > 1 {
		to += "." + strconv.Itoa(number)
	}
	if err := os.Rename(dir, to); err != nil {
		return fmt.Errorf("bus: moving the standalone store aside: %w", err)
	}
	s.logger.Info("put the store of the standalone bus aside", "store", to)
	return nil
}

// removeAsideStore removes a store that was carried over. It gets another
// name first: a store removed half way may have lost its marker, and would be
// carried over again with keys that were deleted since.
func (s *Server) removeAsideStore(dir string) error {
	doomed := s.StandaloneStoreDir() + ".remove"
	if err := os.RemoveAll(doomed); err != nil {
		return err
	}
	if err := os.Rename(dir, doomed); err != nil {
		return err
	}
	return os.RemoveAll(doomed)
}

func hasMarker(dir, name string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("bus: %w", err)
	}
	return true, nil
}

// writeMarker writes a marker, which holds the time for the reader of the
// directory, and makes the directory when it is missing. A marker that is
// there stays.
func writeMarker(dir, name string) error {
	if there, err := hasMarker(dir, name); err != nil || there {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339) + "\n"
	if err := file.WriteAtomicWithPerms(filepath.Join(dir, name), []byte(now), 0o700, 0o600); err != nil {
		return fmt.Errorf("bus: %w", err)
	}
	return nil
}

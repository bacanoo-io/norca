// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// record says what a card changes in the network of its allocation, and how that was
// before. It is written before the first change and removed after the last one is
// undone, so an agent that ends in between leaves what the next one needs.
type record struct {
	ID      virt.VMID
	Card    string
	Network string // the path of the network
	Where   place  // the network that had this path
	Before  map[string]string
	// Interface is nil if the card does not change it.
	Interface *linkState `json:",omitempty"`
}

// place is one network namespace, and no other one, ever. The path does not say that,
// because the next namespace of an allocation has the same. Neither does the inode,
// because the kernel gives it to the next namespace at once.
type place struct {
	Boot   string // the ID of the boot, because the cookies begin anew with each
	Cookie uint64
}

// errForeign says that the names of a card belong to another card already.
var errForeign = errors.New("the names of its interfaces belong to another card")

// errNoRecord says that somebody removed the record of a card that is still there.
var errNoRecord = errors.New("the record is gone, and the card is still there")

// deviceNames returns the names of the interfaces of a card at the host. They have at
// most 15 characters, so there is a part of a sum in them, and not of the ID of the
// allocation, which two allocations can share.
func deviceNames(id virt.VMID, card string) (tap, pair string) {
	sum := sha256.Sum256([]byte(string(id) + "/" + card)) // an ID has no slash
	part := hex.EncodeToString(sum[:4])
	return "nt" + part, "nv" + part
}

// restoreKey is the name of the record in Connection.Restore.
const restoreKey = "record"

func (r *record) restore() (map[string]string, error) {
	data, err := json.Marshal(r)
	return map[string]string{restoreKey: string(data)}, err
}

// copyOf returns the record that Connect returned with a connection.
func copyOf(c *virt.Connection) (*record, error) {
	var rec record
	if err := json.Unmarshal([]byte(c.Restore[restoreKey]), &rec); err != nil {
		return nil, fmt.Errorf("the connection does not say how the network of the allocation was: %w", err)
	}
	if rec.ID != c.Config.ID || rec.Card != c.Config.Name || rec.Network != c.Config.Network {
		return nil, errors.New("the connection has the record of another card")
	}
	return &rec, nil
}

// records are the records of this host, a file for each card.
type records struct{ dir string }

const (
	recordEnd = ".json"
	newEnd    = ".new" // of a file that is not whole yet
)

func (r records) path(id virt.VMID, card string) string {
	tap, _ := deviceNames(id, card)
	return filepath.Join(r.dir, tap+recordEnd)
}

// write stores a record, whole or not at all.
func (r records) write(rec *record) error {
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	path := r.path(rec.ID, rec.Card)
	f, err := os.OpenFile(path+newEnd, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(path+newEnd, path)
}

// read returns the record of a card, nil if there is none.
func (r records) read(id virt.VMID, card string) (*record, error) {
	path := r.path(id, card)
	rec, err := r.readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if rec.ID != id || rec.Card != card {
		return nil, fmt.Errorf("%w, %s of the VM %s, by %s", errForeign, rec.Card, rec.ID, path)
	}
	return rec, nil
}

// readFile reads one record. Its file has to be the one of its card. Else it says nothing
// about the interfaces that have the name of the file.
func (r records) readFile(path string) (*record, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rec record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", path, err)
	}
	if rec.ID == "" || rec.Card == "" || r.path(rec.ID, rec.Card) != path {
		return nil, fmt.Errorf("%s is damaged: it does not have the ID and the name of its card", path)
	}
	return &rec, nil
}

// remove takes a record away. It is no error if there is none.
func (r records) remove(id virt.VMID, card string) error {
	path := r.path(id, card)
	for _, path := range []string{path + newEnd, path} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// list returns all records, and the errors of those that nobody can read, whose VM is
// not known.
func (r records) list() (recs []*record, damaged []error, err error) {
	entries, err := os.ReadDir(r.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), recordEnd) {
			continue
		}
		rec, err := r.readFile(filepath.Join(r.dir, e.Name()))
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			damaged = append(damaged, err)
		default:
			recs = append(recs, rec)
		}
	}
	return recs, damaged, nil
}

// all is list for the cards of one VM.
func (r records) all(id virt.VMID) (recs []*record, damaged []error, err error) {
	recs, damaged, err = r.list()
	return slices.DeleteFunc(recs, func(rec *record) bool { return rec.ID != id }), damaged, err
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// proof is what the agent writes down about a VM. libvirt forgets the reason of
// an end when its daemon restarts, and while it is away only the number of the
// process shows that the guest is gone.
type proof struct {
	UUID  string // of the definition
	Owner virt.Owner
	Boot  string // the boot ID of the host

	// Started is written before libvirt is asked, so a VM that did not start yet
	// is never taken for one that ended.
	Started  bool
	PID      int    `json:",omitempty"` // 0: nobody saw the start end, pidUnseen: only its QEMU
	PIDStart uint64 `json:",omitempty"` // another process can get the same number later

	LogBefore string `json:",omitempty"` // the mark of the last run in the log when this one was asked for
	Daemon    int    `json:",omitempty"` // the last daemon of libvirt that was seen while the VM ran

	Ended  bool        `json:",omitempty"`
	Reason virt.Reason `json:",omitempty"`
}

// pidUnseen is for a VM that started, and ended before its QEMU was found.
const pidUnseen = -1

// proofs keeps one file for each VM, and the sockets of their consoles, in a
// directory that only the agent can enter. The directory can be in memory: what
// is in it has no meaning after a restart of the host.
type proofs struct{ dir string }

const proofSuffix = ".json"

func (s proofs) file(id virt.VMID) string { return filepath.Join(s.dir, string(id)+proofSuffix) }

// console is the path of the socket. The ID of a VM can be too long for it.
func (s proofs) console(id virt.VMID) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:8]))
}

func (s proofs) make() error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(s.dir, 0o700)
}

// load returns nil if there is nothing about this VM.
func (s proofs) load(id virt.VMID) (*proof, error) {
	text, err := os.ReadFile(s.file(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := &proof{}
	if err := json.Unmarshal(text, p); err != nil {
		return nil, fmt.Errorf("%s: %w", s.file(id), err)
	}
	return p, nil
}

func (s proofs) store(id virt.VMID, p *proof) error {
	text, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := s.make(); err != nil {
		return err
	}
	// A reader never sees a half of it. The names of VMs have no such ending.
	part := s.file(id) + ".new"
	if err := os.WriteFile(part, text, 0o600); err != nil {
		return err
	}
	return os.Rename(part, s.file(id))
}

func (s proofs) remove(id virt.VMID) error {
	return errors.Join(removeFile(s.console(id)), removeFile(s.file(id)))
}

func (s proofs) all() ([]virt.VMID, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var ids []virt.VMID
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), proofSuffix); ok {
			ids = append(ids, virt.VMID(id))
		}
	}
	return ids, err
}

// removeFile is no error if there is no such file.
func removeFile(path string) error {
	if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

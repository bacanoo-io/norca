// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// ask asks libvirt about a domain. The error is virt.ErrNotFound if there is none.
func ask(l *golibvirt.Libvirt, id virt.VMID) (golibvirt.Domain, *answer, error) {
	dom, err := l.DomainLookupByName(string(id))
	if err != nil {
		return dom, nil, err
	}
	a, err := describe(l, dom)
	return dom, a, err
}

func describe(l *golibvirt.Libvirt, dom golibvirt.Domain) (*answer, error) {
	state, reason, err := l.DomainGetState(dom, 0)
	if err != nil {
		return nil, err
	}
	a := &answer{uuid: uuidOf(dom), state: golibvirt.DomainState(state), reason: reason}
	text, err := l.DomainGetMetadata(dom, int32(golibvirt.DomainMetadataElement), golibvirt.OptString{metadataSpace}, 0)
	switch {
	case hasCode(err, golibvirt.ErrNoDomainMetadata):
		return a, nil // it does not belong to Norca
	case err != nil:
		return nil, err
	}
	// Nobody but Norca writes this element. If it cannot be read, a.meta is nil.
	a.meta, _ = readMetadata(text)
	a.ours = true
	return a, nil
}

// finder returns a function that finds the domain that a VM has now. A call for a
// guest goes on when its caller has left, and the next start has a VM with the same
// ID. So such a call must not look for the ID later, but for the UUID, which is new
// after each Remove. Without the proof there is only the ID.
func (h *Hypervisor) finder(id virt.VMID) func(*golibvirt.Libvirt) (golibvirt.Domain, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p, _ := h.proofs.load(id); p != nil {
		if raw, err := hex.DecodeString(strings.ReplaceAll(p.UUID, "-", "")); err == nil && len(raw) == golibvirt.UUIDBuflen {
			uuid := golibvirt.UUID(raw)
			return func(l *golibvirt.Libvirt) (golibvirt.Domain, error) { return l.DomainLookupByUUID(uuid) }
		}
	}
	return func(l *golibvirt.Libvirt) (golibvirt.Domain, error) { return l.DomainLookupByName(string(id)) }
}

func uuidOf(dom golibvirt.Domain) string {
	u := hex.EncodeToString(dom.UUID[:])
	return u[:8] + "-" + u[8:12] + "-" + u[12:16] + "-" + u[16:20] + "-" + u[20:]
}

func hasCode(err error, code golibvirt.ErrorNumber) bool {
	var answer golibvirt.Error
	return errors.As(err, &answer) && answer.Code == uint32(code)
}

// named makes an error of the pool one for the caller.
func named(what string, id virt.VMID, err error) error {
	switch {
	case err == nil:
		return nil
	case golibvirt.IsNotFound(err):
		return virt.ErrNotFound
	}
	return fmt.Errorf("%s the VM %s: %w", what, id, err)
}

// checkDisk compares a disk with what its file says about the file below it.
// QEMU gets the chain from the definition alone, so with a wrong one the guest
// would silently see other data. A file that is missing is no error here: the
// start fails then.
func checkDisk(disk virt.Disk, head []byte) error {
	if disk.Format != formatQcow2 || len(head) < imageHeadSize {
		return nil
	}
	base := ""
	if at, size := binary.BigEndian.Uint64(head[8:]), uint64(binary.BigEndian.Uint32(head[16:])); at != 0 {
		if at > uint64(len(head)) || size > uint64(len(head))-at {
			return fmt.Errorf("the disk %q names its base in a place that cannot be read", disk.Name)
		}
		base = string(head[at : at+size])
		if !filepath.IsAbs(base) {
			base = filepath.Join(filepath.Dir(disk.Path), base)
		}
		// All other checks are the same as for an image.
		head = append([]byte(nil), head...)
		clear(head[8:16])
	}
	if base != disk.Base {
		return fmt.Errorf("the disk %q has another base than the driver says", disk.Name)
	}
	if err := checkHeader(head, formatQcow2); err != nil {
		return fmt.Errorf("the disk %q: %w", disk.Name, err)
	}
	return nil
}

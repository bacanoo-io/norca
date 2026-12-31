// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// fingerprintOff says that the driver is off. VMs from before it was turned off go on, and
// the servers give their CPU and memory to others. Nobody else would say so. The driver only
// names them, because an operator can want to keep them.
func (d *Driver) fingerprintOff(ctx context.Context, found chan<- *drivers.Fingerprint) {
	told := ""
	for {
		ids, err := d.runningVMs()
		text := offText(ids, err)
		if text != told {
			if err != nil {
				d.log.Warn("the driver is disabled, and it cannot be read if VMs still run", "error", err)
			} else if len(ids) > 0 {
				d.log.Warn("the driver is disabled, and its VMs still run", "vms", ids)
			}
			select {
			case found <- &drivers.Fingerprint{Health: drivers.HealthStateUndetected, HealthDescription: text}:
				told = text
			case <-ctx.Done():
				return
			case <-d.ctx.Done():
				return
			}
		}
		var again <-chan time.Time // never, if there is none: a driver that is off starts no VM
		if err != nil || len(ids) > 0 {
			again = time.After(d.times.list)
		}
		// The channel stays open, or the client would ask again.
		select {
		case <-again:
		case <-ctx.Done():
			return
		case <-d.ctx.Done():
			return
		}
	}
}

func offText(ids []virt.VMID, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("disabled. It cannot be read if VMs of this driver still run: %v", err)
	case len(ids) == 0:
		return "disabled"
	}
	var names []string
	for _, id := range ids[:min(len(ids), maxNotes)] {
		names = append(names, string(id))
	}
	text := strings.Join(names, ", ")
	if more := len(ids) - len(names); more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return fmt.Sprintf("disabled, but %d VMs of this driver still run, and the servers do not know what they use: %s. "+
		"Enable the driver again, and the client ends those that no allocation needs, or end them by hand. "+
		"The next time, drain the node before the driver is disabled", len(ids), text)
}

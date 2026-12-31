// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	pstructs "github.com/bacanoo-io/norca/norca/plugins/shared/structs"
)

const (
	attrPrefix = "driver.vm."

	// uniquePrefix is for what is different on each node. Nodes that differ only in it are
	// of the same class for the scheduler.
	uniquePrefix = "unique.driver.vm."

	// maxNotes is how many things the text at the node names.
	maxNotes = 3
)

// Fingerprint says every half minute what this host can do.
func (d *Driver) Fingerprint(ctx context.Context) (<-chan *drivers.Fingerprint, error) {
	found := make(chan *drivers.Fingerprint)
	go func() {
		defer close(found)
		if !d.isOn() {
			off := &drivers.Fingerprint{Health: drivers.HealthStateUndetected, HealthDescription: "disabled"}
			select {
			case found <- off:
				// The channel stays open, or the client would ask again.
				select {
				case <-ctx.Done():
				case <-d.ctx.Done():
				}
			case <-ctx.Done():
			case <-d.ctx.Done():
			}
			return
		}
		sent := map[string]string{}
		for {
			// This is asked before the look. The pools can open during it, and then the
			// answer does not have them yet.
			wait, opened := d.times.list, (<-chan struct{})(nil)
			if !d.isOpen() {
				wait, opened = d.times.again, d.allOpen
			}
			select {
			case found <- d.fingerprint(ctx, sent):
			case <-ctx.Done():
				return
			case <-d.ctx.Done():
				return
			}
			next := time.NewTimer(wait)
			select {
			case <-next.C:
			case <-opened: // from now on VMs can be placed here
				next.Stop()
			case <-ctx.Done():
				next.Stop()
				return
			case <-d.ctx.Done():
				next.Stop()
				return
			}
		}
	}()
	return found, nil
}

func (d *Driver) isOpen() bool {
	select {
	case <-d.allOpen:
		return true
	default:
		return false
	}
}

// fingerprint looks at the host. sent has the attributes that the client got, and is changed.
func (d *Driver) fingerprint(ctx context.Context, sent map[string]string) *drivers.Fingerprint {
	attributes, notes, err := d.attributes(ctx)
	fp := &drivers.Fingerprint{Attributes: map[string]*pstructs.Attribute{}}
	if err != nil {
		// What this host can do is not known now. The client keeps what it got, and places
		// no VM here.
		fp.Health, fp.HealthDescription = drivers.HealthStateUnhealthy, err.Error()
	} else {
		fp.Health, fp.HealthDescription = drivers.HealthStateHealthy, drivers.DriverHealthy
		if len(notes) > maxNotes {
			notes = append(notes[:maxNotes:maxNotes], fmt.Sprintf("and %d more, see the log", len(notes)-maxNotes))
		}
		if len(notes) > 0 {
			fp.HealthDescription += ". " + strings.Join(notes, ". ")
		}
		keepSpace(attributes, sent)
		for name := range sent {
			if _, ok := attributes[name]; !ok {
				attributes[name] = "" // the client deletes it
			}
		}
		maps.Copy(sent, attributes)
	}
	for name, value := range sent {
		fp.Attributes[name] = pstructs.NewStringAttribute(value)
	}
	return fp
}

// attributes returns what the node gets, and what an operator should know. An error means
// that no VM can start here now.
func (d *Driver) attributes(ctx context.Context) (map[string]string, []string, error) {
	d.mu.Lock()
	host, disks, problem, config, notes := d.host, d.disks, d.problem, d.config, slices.Clone(d.notes)
	d.mu.Unlock()
	if host == nil {
		if problem == nil {
			problem = errors.New("the hypervisor is being opened")
		}
		return nil, nil, problem
	}
	limited, cancel := context.WithTimeout(ctx, d.times.call)
	defer cancel()
	known, err := host.Hypervisor.Capabilities(limited)
	if err != nil {
		return nil, nil, fmt.Errorf("the hypervisor does not answer: %w", err)
	}
	if !known.Healthy {
		return nil, nil, errors.New(known.Problem)
	}
	features, err := host.Network.Check(limited)
	if err != nil {
		return nil, nil, fmt.Errorf("no VM can have a network here: %w", err)
	}
	if err := host.Disks.Check(limited); err != nil {
		return nil, nil, fmt.Errorf("no VM can have a disk here: %w", err)
	}
	if disks == nil {
		if problem == nil {
			problem = errors.New("the pools are being opened")
		}
		return nil, nil, problem
	}

	all := map[string]string{}
	for name, value := range known.Attributes {
		all[attrPrefix+name] = value
	}
	for name, ok := range features {
		if ok {
			all[attrPrefix+"network."+name] = "1"
		}
	}
	address, err := migrationAddress(config)
	if err != nil {
		notes = append(notes, err.Error())
	} else if address != "" {
		all[uniquePrefix+"migration_address"] = address
	}
	isUsable := false
	for _, pool := range disks.Space() {
		if pool.Problem != "" {
			notes = append(notes, fmt.Sprintf("the pool %q cannot be used: %s", pool.Name, pool.Problem))
			continue
		}
		isUsable = true
		// The servers ask for this one if a job names the pool. It is not unique and says
		// nothing of the size, so that nodes with the same pools are of the same class.
		all[attrPrefix+"pool."+pool.Name] = "1"
		all[spaceAttribute(pool.Name, "total")] = strconv.FormatInt(pool.TotalBytes, 10)
		all[spaceAttribute(pool.Name, "free")] = strconv.FormatInt(pool.FreeBytes, 10)
	}
	if !isUsable {
		return nil, nil, errors.New(strings.Join(notes, ". "))
	}
	return all, notes, nil
}

func spaceAttribute(pool, what string) string {
	return uniquePrefix + "pool." + pool + "." + what + "_bytes"
}

// keepSpace keeps the free space that the client knows until it has changed by a twentieth
// of the pool. Else each fingerprint would write the node anew.
func keepSpace(now, sent map[string]string) {
	for name, value := range now {
		pool, isFree := strings.CutSuffix(name, ".free_bytes")
		if !isFree || !strings.HasPrefix(name, uniquePrefix) {
			continue
		}
		free, _ := strconv.ParseInt(value, 10, 64)
		total, _ := strconv.ParseInt(now[pool+".total_bytes"], 10, 64)
		before, err := strconv.ParseInt(sent[name], 10, 64)
		if err == nil && max(free-before, before-free) < total/20 && sent[pool+".total_bytes"] == now[pool+".total_bytes"] {
			now[name] = sent[name]
		}
	}
}

// migrationAddress returns where this host takes VMs that move, or nothing if the config does
// not say it.
func migrationAddress(c *Config) (string, error) {
	if c.MigrationAddress != "" || c.MigrationInterface == "" {
		return c.MigrationAddress, nil
	}
	card, err := net.InterfaceByName(c.MigrationInterface)
	if err != nil {
		return "", fmt.Errorf("migration_interface %q: %w", c.MigrationInterface, err)
	}
	addresses, err := card.Addrs()
	if err != nil {
		return "", fmt.Errorf("migration_interface %q: %w", c.MigrationInterface, err)
	}
	for _, address := range addresses {
		if prefix, err := netip.ParsePrefix(address.String()); err == nil && prefix.Addr().Unmap().Is4() {
			return prefix.Addr().Unmap().String(), nil
		}
	}
	return "", fmt.Errorf("migration_interface %q has no IPv4 address", c.MigrationInterface)
}

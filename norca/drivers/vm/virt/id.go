// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// VMID names a VM on its host: "norca-<allocation>-<task>". It has only letters,
// digits, dots, dashes and underscores, and at most 80 characters, so it can be
// the name of a domain or of a file. The path of a socket has a limit of its
// own, near 107 bytes on Linux.
type VMID string

const (
	maxTaskPart = 32
	taskSumLen  = 8
)

var (
	plainTask = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// A task whose own name looks like one that was cut gets a sum too. So no
	// task can have the name that another one gets here.
	looksCut = regexp.MustCompile(`-[0-9a-f]{8}$`)
)

// NewVMID returns the ID of the VM of a task. The same task always has the same
// ID. A name that is too long, or that has other characters, is cut and gets a
// part of its SHA-256, so that two such names do not get one ID.
func NewVMID(allocID, task string) VMID {
	part := task
	if len(task) > maxTaskPart || !plainTask.MatchString(task) || looksCut.MatchString(task) {
		sum := sha256.Sum256([]byte(task))
		clean := strings.Map(func(r rune) rune {
			if plainTask.MatchString(string(r)) {
				return r
			}
			return '_'
		}, task)
		clean = clean[:min(len(clean), maxTaskPart-taskSumLen-1)]
		part = clean + "-" + hex.EncodeToString(sum[:])[:taskSumLen]
	}
	return VMID("norca-" + allocID + "-" + part)
}

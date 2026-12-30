// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package hostnet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// neededModules are the parts of the kernel for a card with the mode "bridge". Some
// distributions have a few of them in a package of their own. The counters need
// nft_objref too, but newer kernels have it built in and do not say so anywhere.
var neededModules = []string{
	"tun", "veth",
	"sch_ingress", "cls_matchall", "act_mirred",
	"nf_tables", "nft_ct", "nft_chain_nat", "nft_nat",
	"af_packet",
}

// Check looks if the kernel has what the cards need. It changes nothing, so it does not
// wait for the other calls. A module that is not loaded counts, because the kernel
// loads it with the first card.
func (n *Network) Check(ctx context.Context) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, err := os.ReadFile(filepath.Join(n.proc, "sys/kernel/osrelease"))
	if err != nil {
		return nil, err
	}
	missing, err := missingModules(filepath.Join(n.sys, "module"), filepath.Join(n.lib, strings.TrimSpace(string(release))), neededModules)
	if err != nil {
		return nil, fmt.Errorf("failed to read the modules of the kernel: %w", err)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the kernel lacks modules for the network of a VM: %s", strings.Join(missing, ", "))
	}
	if _, err := os.Stat("/dev/net/tun"); errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("the host has no /dev/net/tun, the module tun is not loaded")
	} else if err != nil {
		return nil, err
	}
	if _, err := networkCookie(); err != nil {
		return nil, err
	}
	return map[string]bool{string(virt.CardTranslated): true}, nil
}

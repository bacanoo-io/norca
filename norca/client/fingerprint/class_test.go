// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fingerprint

import (
	"fmt"
	"maps"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/version"
	"github.com/shoenig/test/must"
)

// Two equal nodes that differ only in their address and ID are of one computed class, whatever this
// computer is. A new attribute that is unique to a node or changes from start to start fails here.
func TestFingerprints_ComputedClass(t *testing.T) {
	ci.Parallel(t)
	logger := testlog.HCLogger(t)
	of := func(number int) *structs.Node {
		node := &structs.Node{
			ID:         fmt.Sprint("node-", number),
			HTTPAddr:   fmt.Sprintf("10.0.0.%d:4646", number),
			Attributes: map[string]string{},
		}
		cfg := config.DefaultConfig()
		cfg.Version = version.GetVersion()
		cfg.StateDir, cfg.AllocDir = t.TempDir(), t.TempDir()
		cfg.Node = node
		for name := range hostFingerprinters {
			if name == "consul" || name == "vault" {
				continue // they ask other programs
			}
			if name == "network" && runtime.GOOS == "windows" {
				continue // it takes 10 seconds, and all that it gives is in the unique namespace
			}
			f, err := NewFingerprint(name, logger)
			must.NoError(t, err)
			var resp FingerprintResponse
			if err := f.Fingerprint(&FingerprintRequest{Config: cfg, Node: node}, &resp); err != nil {
				t.Logf("%s: %v", name, err) // this computer may lack something
				continue
			}
			maps.Copy(node.Attributes, resp.Attributes)
		}
		must.NoError(t, node.ComputeClass())
		return node
	}
	one, other := of(1), of(2)
	for name, value := range one.Attributes {
		if value != other.Attributes[name] {
			t.Logf("differs: %s", name)
		}
	}
	must.Eq(t, one.ComputedClass, other.ComputedClass)

	// Another equal computer measures a little more, by whatever names
	measured := 0
	for name := range other.Attributes {
		if strings.HasPrefix(name, "cpu.frequency") || strings.HasPrefix(name, "cpu.totalcompute") || strings.HasPrefix(name, "memory.") {
			other.Attributes[name] += "1"
			measured++
		}
	}
	must.GreaterEq(t, 2, measured) // the memory and the total compute are always there
	must.NoError(t, other.ComputeClass())
	must.Eq(t, one.ComputedClass, other.ComputedClass)
}

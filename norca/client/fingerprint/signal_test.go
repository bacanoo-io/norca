// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fingerprint

import (
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestSignalFingerprint(t *testing.T) {
	ci.Parallel(t)

	fp := NewSignalFingerprint(testlog.HCLogger(t))
	node := &structs.Node{
		Attributes: make(map[string]string),
	}

	response := assertFingerprintOK(t, fp, node)
	assertNodeAttributeContains(t, response.Attributes, "os.signals")
}

// The signals are a part of the computed class of a node, so equal nodes must name them in the same
// order, and a node after each start of its agent.
func TestSignalFingerprint_Order(t *testing.T) {
	ci.Parallel(t)
	of := func() *structs.Node {
		response := assertFingerprintOK(t, NewSignalFingerprint(testlog.HCLogger(t)), &structs.Node{})
		node := &structs.Node{Attributes: response.Attributes}
		must.NoError(t, node.ComputeClass())
		return node
	}
	first, second := of(), of()
	must.True(t, slices.IsSorted(strings.Split(first.Attributes["os.signals"], ",")))
	must.Eq(t, first.Attributes["os.signals"], second.Attributes["os.signals"])
	must.Eq(t, first.ComputedClass, second.ComputedClass)
}

// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fingerprint

import (
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/consul-template/signals"
	log "github.com/hashicorp/go-hclog"
)

// SignalFingerprint is used to fingerprint the available signals
type SignalFingerprint struct {
	StaticFingerprinter
	logger log.Logger
}

// NewSignalFingerprint is used to create a Signal fingerprint
func NewSignalFingerprint(logger log.Logger) Fingerprint {
	f := &SignalFingerprint{logger: logger.Named("signals")}
	return f
}

func (f *SignalFingerprint) Fingerprint(req *FingerprintRequest, resp *FingerprintResponse) error {
	// Sorted, because the attribute is a part of the computed class of the node
	names := slices.Sorted(maps.Keys(signals.SignalLookup))
	resp.AddAttribute("os.signals", strings.Join(names, ","))
	resp.Detected = true
	return nil
}

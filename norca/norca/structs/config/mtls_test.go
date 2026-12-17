// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
)

// TestMTLSConfig_CAActivationDelay checks the delay between the preparation
// and the activation of the next CA: 30 days by default, zero accepted (the
// one-step rotation), a negative value refused, and the value kept through
// Copy and Merge.
func TestMTLSConfig_CAActivationDelay(t *testing.T) {
	ci.Parallel(t)

	conf := DefaultMTLSConfig()
	must.NotNil(t, conf.CAActivationDelay)
	must.Eq(t, 720*time.Hour, *conf.CAActivationDelay)
	must.Eq(t, 720*time.Hour, conf.ActivationDelay())
	must.Eq(t, DefaultMTLSCAActivationDelay, (*MTLSConfig)(nil).ActivationDelay())

	zero := &MTLSConfig{CAActivationDelayHCL: "0s"}
	must.NoError(t, zero.Finalize())
	must.Eq(t, time.Duration(0), zero.ActivationDelay())

	week := &MTLSConfig{CAActivationDelayHCL: "168h"}
	must.NoError(t, week.Finalize())
	must.Eq(t, 168*time.Hour, week.ActivationDelay())

	negative := &MTLSConfig{CAActivationDelayHCL: "-1h"}
	must.ErrorContains(t, negative.Finalize(), "ca_activation_delay must not be negative")

	invalid := &MTLSConfig{CAActivationDelayHCL: "soon"}
	must.ErrorContains(t, invalid.Finalize(), "invalid ca_activation_delay")

	// A zero set in code is kept, not replaced by the default.
	inCode := &MTLSConfig{CAActivationDelay: pointer.Of(time.Duration(0))}
	must.NoError(t, inCode.Finalize())
	must.Eq(t, time.Duration(0), inCode.ActivationDelay())

	// Copy does not share the value; Merge takes the one of the other side.
	cp := zero.Copy()
	*cp.CAActivationDelay = time.Hour
	must.Eq(t, time.Duration(0), zero.ActivationDelay())
	merged := DefaultMTLSConfig().Merge(&MTLSConfig{CAActivationDelayHCL: "0s"})
	must.NoError(t, merged.Finalize())
	must.Eq(t, time.Duration(0), merged.ActivationDelay())
	merged = (&MTLSConfig{CAActivationDelayHCL: "0s"}).Merge(&MTLSConfig{})
	must.NoError(t, merged.Finalize())
	must.Eq(t, time.Duration(0), merged.ActivationDelay())
}

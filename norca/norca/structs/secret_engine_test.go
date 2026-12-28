// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"math"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestSecretEngine_ValidateRoles(t *testing.T) {
	ci.Parallel(t)

	role := func(ttl, maxTTL time.Duration) *SecretEngineRole {
		return &SecretEngineRole{Name: "app", TTL: ttl, MaxTTL: maxTTL}
	}
	cases := []struct {
		name   string
		role   *SecretEngineRole
		errStr string
	}{
		{"the defaults", role(0, 0), ""},
		{"no role", nil, "empty role"},
		{"ttl too short", role(time.Millisecond, 0), "ttl must be at least"},
		{"max_ttl shorter than ttl", role(time.Hour, time.Minute), "max_ttl must not be shorter"},
		{"the longest", role(SecretLeaseMaxTTL, SecretLeaseMaxTTL), ""},
		{"max_ttl too long", role(time.Hour, SecretLeaseMaxTTL+1), "max_ttl must be at most"},
		{"ttl too long", role(SecretLeaseMaxTTL+1, 0), "max_ttl must be at most"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := &SecretEngine{Namespace: "default", Name: "db", Type: SecretEngineTypeOperator,
				Operator: &SecretEngineOperator{Service: "pg"}, Roles: []*SecretEngineRole{tc.role}}
			e.Canonicalize()
			err := e.Validate()
			if tc.errStr != "" {
				must.ErrorContains(t, err, tc.errStr)
				return
			}
			must.NoError(t, err)
		})
	}

	// The end of the longest lease is a time that the clock of the leases,
	// nanoseconds in an int64, can hold.
	must.True(t, time.Now().Add(SecretLeaseMaxTTL).Before(time.Unix(0, math.MaxInt64)))
}

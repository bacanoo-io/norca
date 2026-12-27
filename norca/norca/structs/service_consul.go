// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/args"
)

// What Consul takes as the metadata of a service.
const (
	consulMetaPairs    = 64
	consulMetaKeyLen   = 128
	consulMetaValueLen = 512

	// consulMetaSource is the key that the client adds.
	consulMetaSource = "external-source"
)

var consulMetaKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// validateConsulRegistration returns the values that Consul would refuse when
// the client registers the service. A value with an interpolation is left to
// the client.
func (s *Service) validateConsulRegistration() []error {
	var errs []error
	refuse := func(field, format string, a ...any) {
		errs = append(errs, fmt.Errorf("Service %s invalid: %s %s", s.Name, field, fmt.Sprintf(format, a...)))
	}

	// also in the brackets that a URL needs
	if addr, err := netip.ParseAddr(strings.Trim(s.Address, "[]")); err == nil && addr.IsUnspecified() {
		refuse("address", "%s is no address that a client of the service can reach, and Consul refuses it: "+
			"leave address out for that of the node", s.Address)
	}

	for _, block := range []struct {
		field string
		meta  map[string]string
	}{{"meta", s.Meta}, {"canary_meta", s.CanaryMeta}} {
		pairs := 1 // the one of the client
		for _, key := range slices.Sorted(maps.Keys(block.meta)) {
			if key != consulMetaSource {
				pairs++
			}
			switch {
			case args.ContainsEnv(key):
			case !consulMetaKey.MatchString(key):
				refuse(block.field, "has the key %q: a key for Consul has only letters, digits, \"-\" and \"_\"", key)
			case len(key) > consulMetaKeyLen:
				refuse(block.field, "has the key %q with %d characters: Consul takes at most %d", key, len(key), consulMetaKeyLen)
			}
			if value := block.meta[key]; !args.ContainsEnv(value) && len(value) > consulMetaValueLen {
				refuse(block.field, "has a value with %d characters for the key %q: Consul takes at most %d", len(value), key, consulMetaValueLen)
			}
		}
		if pairs > consulMetaPairs {
			refuse(block.field, "has too many keys: Consul takes at most %d with the key %q, which the client adds",
				consulMetaPairs, consulMetaSource)
		}
	}
	return errs
}

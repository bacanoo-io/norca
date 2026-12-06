// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang

import "github.com/zclconf/go-cty/cty"

// ServiceRefType is the type of a service reference (design
// service-lookups 7.1): the plain object one module gives another in an
// output, which service_address() and service_addresses() take for a name.
// It is an object and not a capsule because values cross into the
// evaluation of a child module through msgpack.
var ServiceRefType = cty.Object(map[string]cty.Type{
	"service":     cty.String,
	"namespace":   cty.String,
	"region":      cty.String,
	"min":         cty.Number,
	"datacenters": cty.List(cty.String),
	"shared":      cty.Bool,
})

// IsServiceRef reports whether v is a service reference: of ServiceRefType,
// known and not null. Its attributes may be unknown yet.
func IsServiceRef(v cty.Value) bool {
	return v.Type().Equals(ServiceRefType) && v.IsKnown() && !v.IsNull()
}

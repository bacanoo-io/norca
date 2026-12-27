// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"net/http"

	"github.com/bacanoo-io/norca/norca/norca/objectschema"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// validateReleaseVariables validates the effective variable values of a pack
// and its dependencies against their variables schemas (variables_schema in
// metadata.hcl), with the JSON Schema validator of object kinds. The client
// validates them before it renders the pack; the servers check again, so
// that releases applied through the API keep to the schemas too. The values
// of a pack without an entry in values validate as an empty object.
func validateReleaseVariables(schemas []*structs.ReleaseVariablesSchema, values map[string]map[string]any) error {
	size := 0
	packs := make(map[string]struct{}, len(schemas))
	for _, s := range schemas {
		if s == nil {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "empty variables schema")
		}
		if _, ok := packs[s.Pack]; ok {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "module %q has more than one variables schema", s.Pack)
		}
		packs[s.Pack] = struct{}{}
		size += len(s.Schema)
	}
	if size > structs.MaxReleaseVariablesSchemaSize {
		return structs.NewErrRPCCodedf(http.StatusRequestEntityTooLarge,
			"the variables schemas are %d bytes, at most %d are allowed", size, structs.MaxReleaseVariablesSchemaSize)
	}
	batch := objectschema.NewBatch()
	for _, s := range schemas {
		if err := validatePackVariables(batch, s.Pack, s.Schema, values[s.Pack]); err != nil {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
		}
	}
	return nil
}

// validatePackVariables validates the variable values of one pack against
// its variables schema. Variables without a value (null) are left out, so
// that "required" reports unset variables.
func validatePackVariables(batch *objectschema.Batch, pack, schema string, values map[string]any) error {
	compiled, err := batch.CompileDocument("pack-variables/"+pack, schema)
	if err != nil {
		return fmt.Errorf("the variables_schema of module %q is invalid: %v", pack, err)
	}
	doc := make(map[string]any, len(values))
	for k, v := range values {
		if v != nil {
			doc[k] = v
		}
	}
	if err := compiled.ValidateValue(doc); err != nil {
		return fmt.Errorf("the variables of module %q do not match its variables_schema: %v", pack, err)
	}
	return nil
}

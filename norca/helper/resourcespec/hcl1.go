// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

// Modified by Norca contributors (2026): moved from the command package
// (namespace_apply.go, quota_apply.go, var_put.go) so that norca pack can
// parse the same specifications; the functions were exported and renamed.

package resourcespec

import (
	"fmt"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/hashicorp/go-multierror"
	"github.com/hashicorp/hcl"
	"github.com/hashicorp/hcl/hcl/ast"
	"github.com/mitchellh/mapstructure"
)

// ParseNamespace is used to parse the namespace specification from HCL
func ParseNamespace(input []byte) (*api.Namespace, error) {
	root, err := hcl.ParseBytes(input)
	if err != nil {
		return nil, err
	}

	// Top-level item should be a list
	list, ok := root.Node.(*ast.ObjectList)
	if !ok {
		return nil, fmt.Errorf("error parsing: root should be an object")
	}

	var spec api.Namespace
	if err := parseNamespaceSpecImpl(&spec, list); err != nil {
		return nil, err
	}

	return &spec, nil
}

// parseNamespaceSpecImpl parses the namespace specification taking as input the
// AST tree. An unknown key is an error: a restriction with a typing mistake in
// its name would be missing without a word.
func parseNamespaceSpecImpl(result *api.Namespace, list *ast.ObjectList) error {
	valid := []string{"name", "description", "quota", "capabilities", "node_pool_config", "meta"}
	if err := checkHCLKeys(list, valid); err != nil {
		return err
	}

	// Decode the full thing into a map[string]interface for ease
	var m map[string]interface{}
	if err := hcl.DecodeObject(&m, list); err != nil {
		return err
	}

	delete(m, "capabilities")
	delete(m, "meta")
	delete(m, "node_pool_config")

	// Decode the rest
	if err := mapstructure.WeakDecode(m, result); err != nil {
		return err
	}

	if err := parseNamespaceBlock(&result.Capabilities, list, "capabilities",
		"enabled_task_drivers", "disabled_task_drivers"); err != nil {
		return err
	}
	if err := parseNamespaceBlock(&result.NodePoolConfiguration, list, "node_pool_config",
		"default", "allowed", "denied"); err != nil {
		return err
	}

	meta, err := mergedStringMap("meta", list)
	if err != nil {
		return err
	}
	result.Meta = meta
	return nil
}

// parseNamespaceBlock parses the block of a namespace specification that may
// be there once, allowing only the given keys.
func parseNamespaceBlock[T any](result **T, list *ast.ObjectList, name string, valid ...string) error {
	items := list.Filter(name).Items
	if len(items) == 0 {
		return nil
	}
	if len(items) > 1 {
		return fmt.Errorf("only one %q block allowed", name)
	}
	if len(items[0].Keys) > 0 {
		return fmt.Errorf("the block %s takes no label", name)
	}
	obj, ok := items[0].Val.(*ast.ObjectType)
	if !ok {
		return fmt.Errorf("%s is not a block", name)
	}
	if err := checkHCLKeys(obj, valid); err != nil {
		return multierror.Prefix(err, name+" ->")
	}
	return hcl.DecodeObject(result, obj.List)
}

// parseQuotaSpec is used to parse the quota specification from HCL
func ParseQuota(input []byte) (*api.QuotaSpec, error) {
	root, err := hcl.ParseBytes(input)
	if err != nil {
		return nil, err
	}

	// Top-level item should be a list
	list, ok := root.Node.(*ast.ObjectList)
	if !ok {
		return nil, fmt.Errorf("error parsing: root should be an object")
	}

	var spec api.QuotaSpec
	if err := parseQuotaSpecImpl(&spec, list); err != nil {
		return nil, err
	}

	return &spec, nil
}

// parseQuotaSpecImpl parses the quota spec taking as input the AST tree
func parseQuotaSpecImpl(result *api.QuotaSpec, list *ast.ObjectList) error {
	// Check for invalid keys
	valid := []string{
		"name",
		"description",
		"limit",
		"task_defaults",
		"task_max",
		"enforce",
	}
	if err := checkHCLKeys(list, valid); err != nil {
		return err
	}

	// Decode the full thing into a map[string]interface for ease
	var m map[string]interface{}
	if err := hcl.DecodeObject(&m, list); err != nil {
		return err
	}

	// Manually parse
	delete(m, "limit")
	delete(m, "task_defaults")
	delete(m, "task_max")

	// Decode the rest
	if err := mapstructure.WeakDecode(m, result); err != nil {
		return err
	}

	// Parse limits
	if o := list.Filter("limit"); len(o.Items) > 0 {
		if err := parseQuotaLimits(&result.Limits, o); err != nil {
			return multierror.Prefix(err, "limit ->")
		}
	}

	// Parse the task level defaults and maximums
	if o := list.Filter("task_defaults"); len(o.Items) > 0 {
		result.TaskDefaults = new(api.Resources)
		if err := parseQuotaResourceBlock("task_defaults", result.TaskDefaults, o, "cpu", "memory", "memory_max"); err != nil {
			return multierror.Prefix(err, "task_defaults ->")
		}
	}
	if o := list.Filter("task_max"); len(o.Items) > 0 {
		result.TaskMax = new(api.Resources)
		if err := parseQuotaResourceBlock("task_max", result.TaskMax, o, "cpu", "cores", "memory", "memory_max"); err != nil {
			return multierror.Prefix(err, "task_max ->")
		}
	}

	return nil
}

// parseQuotaLimits parses the quota limits
func parseQuotaLimits(result *[]*api.QuotaLimit, list *ast.ObjectList) error {
	for _, o := range list.Elem().Items {
		// Check for invalid keys
		valid := []string{
			"region",
			"region_limit",
			"variables_limit",
			"allocations",
		}
		if err := checkHCLKeys(o.Val, valid); err != nil {
			return err
		}

		var m map[string]interface{}
		if err := hcl.DecodeObject(&m, o.Val); err != nil {
			return err
		}

		// Manually parse
		delete(m, "region_limit")

		// Decode the rest
		var limit api.QuotaLimit
		if err := mapstructure.WeakDecode(m, &limit); err != nil {
			return err
		}

		// We need this later
		var listVal *ast.ObjectList
		if ot, ok := o.Val.(*ast.ObjectType); ok {
			listVal = ot.List
		} else {
			return fmt.Errorf("limit should be an object")
		}

		// Parse limits
		if o := listVal.Filter("region_limit"); len(o.Items) > 0 {
			limit.RegionLimit = new(api.Resources)
			if err := parseQuotaResource(limit.RegionLimit, o); err != nil {
				return multierror.Prefix(err, "region_limit ->")
			}
		}

		*result = append(*result, &limit)
	}

	return nil
}

// parseQuotaResource parses the region_limit resources
func parseQuotaResource(result *api.Resources, list *ast.ObjectList) error {
	return parseQuotaResourceBlock("region_limit", result, list, "cpu", "memory", "memory_max")
}

// parseQuotaResourceBlock parses a resources block of a quota specification,
// allowing only the given keys.
func parseQuotaResourceBlock(name string, result *api.Resources, list *ast.ObjectList, valid ...string) error {
	list = list.Elem()
	if len(list.Items) == 0 {
		return nil
	}
	if len(list.Items) > 1 {
		return fmt.Errorf("only one %q block allowed", name)
	}

	// Get our resource object
	o := list.Items[0]

	// We need this later
	var listVal *ast.ObjectList
	if ot, ok := o.Val.(*ast.ObjectType); ok {
		listVal = ot.List
	} else {
		return fmt.Errorf("resource: should be an object")
	}

	// Check for invalid keys
	if err := checkHCLKeys(listVal, valid); err != nil {
		return multierror.Prefix(err, "resources ->")
	}

	var m map[string]interface{}
	if err := hcl.DecodeObject(&m, o.Val); err != nil {
		return err
	}

	if err := mapstructure.WeakDecode(m, result); err != nil {
		return err
	}

	return nil
}

// ParseVariable is used to parse the variable specification
// from HCL
func ParseVariable(input []byte) (*api.Variable, error) {
	root, err := hcl.ParseBytes(input)
	if err != nil {
		return nil, err
	}

	// Top-level item should be a list
	list, ok := root.Node.(*ast.ObjectList)
	if !ok {
		return nil, fmt.Errorf("error parsing: root should be an object")
	}

	var out api.Variable
	if err := parseVariableSpecImpl(&out, list); err != nil {
		return nil, err
	}
	return &out, nil
}

// parseVariableSpecImpl parses the variable taking as input the AST tree
func parseVariableSpecImpl(result *api.Variable, list *ast.ObjectList) error {
	// Decode the full thing into a map[string]interface for ease
	var m map[string]interface{}
	if err := hcl.DecodeObject(&m, list); err != nil {
		return err
	}

	// Check for invalid keys
	valid := []string{
		"namespace",
		"path",
		"create_index",
		"modify_index",
		"create_time",
		"modify_time",
		"items",
	}
	if err := checkHCLKeys(list, valid); err != nil {
		return err
	}

	for _, index := range []string{"create_index", "modify_index"} {
		if value, ok := m[index]; ok {
			vInt, ok := value.(int)
			if !ok {
				return fmt.Errorf("%s must be integer; got (%T) %[2]v", index, value)
			}
			idx := uint64(vInt)
			n := strings.ReplaceAll(cases.Title(language.Und, cases.NoLower).String(strings.ReplaceAll(index, "_", " ")), " ", "")
			m[n] = idx
			delete(m, index)
		}
	}

	for _, index := range []string{"create_time", "modify_time"} {
		if value, ok := m[index]; ok {
			vInt, ok := value.(int)
			if !ok {
				return fmt.Errorf("%s must be a int64; got a (%T) %[2]v", index, value)
			}
			n := strings.ReplaceAll(cases.Title(language.Und, cases.NoLower).String(strings.ReplaceAll(index, "_", " ")), " ", "")
			m[n] = vInt
			delete(m, index)
		}
	}

	// The values of the items are secrets: each is stored as it is written.
	delete(m, "items")
	items, err := mergedStringMap("items", list)
	if err != nil {
		return err
	}

	// Decode the rest
	if err := mapstructure.WeakDecode(m, result); err != nil {
		return err
	}
	result.Items = items

	return nil
}

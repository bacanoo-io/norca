// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package acl

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/hashicorp/hcl"
	"github.com/hashicorp/hcl/hcl/ast"
)

// policyKey is what a block of a policy says about one of its keys.
type policyKey struct {
	// block is the type of the nested block, nil for a value.
	block reflect.Type

	// labeled is whether the nested block has a label. Each of them is a rule
	// of its own; blocks without a label are decoded into one.
	labeled bool

	// list is whether the value is a list. Lists given twice are added up.
	list bool
}

// policyKeys returns the keys of a block and whether the block has a label,
// from the fields that the rules are decoded into.
func policyKeys(t reflect.Type) (keys map[string]policyKey, labeled bool) {
	keys = map[string]policyKey{}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name, opts, _ := strings.Cut(field.Tag.Get("hcl"), ",")
		switch {
		case name == "-" || opts == "unusedKeys":
			continue
		case opts == "key":
			labeled = true
			continue
		case name == "":
			name = field.Name
		}

		key := policyKey{list: field.Type.Kind() == reflect.Slice}
		elem := field.Type
		for elem.Kind() == reflect.Slice || elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		if elem.Kind() == reflect.Struct {
			key.block = elem
			_, key.labeled = policyKeys(elem)
		}
		keys[strings.ToLower(name)] = key
	}
	return keys, labeled
}

// checkPolicyKeys returns an error for a key that its block does not have, and
// for a value that a block has twice.
func checkPolicyKeys(rules string) error {
	root, err := hcl.Parse(rules)
	if err != nil {
		return err
	}
	list, ok := root.Node.(*ast.ObjectList)
	if !ok {
		return fmt.Errorf("the root is not an object")
	}
	return checkBlockKeys("the policy", reflect.TypeFor[Policy](), list.Items)
}

// checkBlockKeys checks the items of one block. In JSON a nested object is an
// item with several keys ("variables", "path", "secret/*"), so an item can
// also stand for the start of a nested block.
func checkBlockKeys(where string, t reflect.Type, items []*ast.ObjectItem) error {
	keys, _ := policyKeys(t)
	seen := map[string]bool{}
	nested := map[string][]*ast.ObjectItem{}

	for _, item := range items {
		if len(item.Keys) == 0 {
			continue
		}
		written := fmt.Sprint(item.Keys[0].Token.Value())
		name := strings.ToLower(written) // the decoder ignores the case
		key, known := keys[name]
		if !known {
			return fmt.Errorf("unknown key %q in %s", written, where)
		}

		inner := &ast.ObjectItem{Keys: item.Keys[1:], Val: item.Val}
		switch {
		case key.block == nil:
			if seen[name] && !key.list {
				return fmt.Errorf("%s is given more than once in %s", name, where)
			}
			seen[name] = true

		case key.labeled:
			if len(inner.Keys) == 0 {
				return fmt.Errorf("%s without a label in %s", name, where)
			}
			block := fmt.Sprintf("%s %q", name, fmt.Sprint(inner.Keys[0].Token.Value()))
			inner.Keys = inner.Keys[1:]
			if len(inner.Keys) > 1 {
				// The JSON parser joins the names of blocks that have nothing but
				// blocks inside, and the decoder then takes the content of the
				// innermost for that of the outermost.
				return fmt.Errorf(`%s has only nested blocks, which can't be read from JSON: add "capabilities": [] to it, or write the policy in HCL`, block)
			}
			if err := checkBlockKeys(block, key.block, blockItems(inner)); err != nil {
				return err
			}

		default:
			nested[name] = append(nested[name], blockItems(inner)...)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(nested)) {
		if err := checkBlockKeys(name+" of "+where, keys[name].block, nested[name]); err != nil {
			return err
		}
	}
	return nil
}

// blockItems returns the items inside of a block.
func blockItems(item *ast.ObjectItem) []*ast.ObjectItem {
	if len(item.Keys) > 0 {
		return []*ast.ObjectItem{item}
	}
	switch val := item.Val.(type) {
	case *ast.ObjectType:
		return val.List.Items
	case *ast.ListType:
		var items []*ast.ObjectItem
		for _, elem := range val.List {
			if object, ok := elem.(*ast.ObjectType); ok {
				items = append(items, object.List.Items...)
			}
		}
		return items
	}
	return nil
}

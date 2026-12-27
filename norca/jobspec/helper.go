// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec

// These functions are copied from helper/funcs.go
// added here to avoid jobspec depending on any other package

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	multierror "github.com/hashicorp/go-multierror"
	"github.com/hashicorp/hcl/hcl/ast"
	"github.com/hashicorp/hcl/hcl/token"
	"github.com/mitchellh/mapstructure"
)

// stringToPtr returns the pointer to a string
func stringToPtr(str string) *string {
	return &str
}

// timeToPtr returns the pointer to a time.Duration.
func timeToPtr(t time.Duration) *time.Duration {
	return &t
}

// boolToPtr returns the pointer to a boolean
func boolToPtr(b bool) *bool {
	return &b
}

func checkHCLKeys(node ast.Node, valid []string) error {
	var list *ast.ObjectList
	switch n := node.(type) {
	case *ast.ObjectList:
		list = n
	case *ast.ObjectType:
		list = n.List
	default:
		return fmt.Errorf("cannot check HCL keys of type %T", n)
	}

	validMap := make(map[string]struct{}, len(valid))
	for _, v := range valid {
		validMap[v] = struct{}{}
	}

	var result error
	for _, item := range list.Items {
		key := item.Keys[0].Token.Value().(string)
		if _, ok := validMap[key]; !ok {
			result = multierror.Append(result, fmt.Errorf(
				"invalid key: %s", key))
		}
	}

	return result
}

// decodeStrings adds the values of the block of strings with the name, such as
// env or meta, to out. A number or a bool is the text that is written there.
func decodeStrings(out *map[string]string, name string, node ast.Node) error {
	var list *ast.ObjectList
	switch n := node.(type) {
	case *ast.ObjectType:
		list = n.List
	case *ast.ListType:
		for _, item := range n.List {
			if err := decodeStrings(out, name, item); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("%s should be a block", name)
	}

	if *out == nil {
		*out = make(map[string]string, len(list.Items))
	}
	seen := make(map[string]bool, len(list.Items))
	for _, item := range list.Items {
		key := item.Keys[0].Token.Value().(string)
		lit, ok := item.Val.(*ast.LiteralType)
		if !ok || len(item.Keys) > 1 {
			return fmt.Errorf("%s: the value of %s is not a string", name, key)
		}
		if seen[key] {
			return fmt.Errorf("%s: %s is defined more than once", name, key)
		}
		seen[key] = true

		switch lit.Token.Type {
		case token.NUMBER, token.FLOAT, token.BOOL:
			(*out)[key] = lit.Token.Text
		default:
			(*out)[key], ok = lit.Token.Value().(string)
			if !ok {
				return fmt.Errorf("%s: the value of %s is not a string", name, key)
			}
		}
	}
	return nil
}

// decodeExact decodes m into result like mapstructure.WeakDecode, and refuses a
// number that does not fit into a small integer field: cut to fit, it would be
// a valid value that means something else.
func decodeExact(m map[string]interface{}, result interface{}) error {
	dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		DecodeHook:       refuseCutNumbers,
		WeaklyTypedInput: true,
		Result:           result,
	})
	if err != nil {
		return err
	}
	return dec.Decode(m)
}

func refuseCutNumbers(_, to reflect.Type, data interface{}) (interface{}, error) {
	var low, high float64
	switch to.Kind() {
	case reflect.Int8:
		low, high = math.MinInt8, math.MaxInt8
	case reflect.Uint8:
		low, high = 0, math.MaxUint8
	default:
		return data, nil
	}

	var n float64
	switch v := data.(type) {
	case int:
		n = float64(v)
	case float64:
		n = v
	default:
		return data, nil
	}
	if n < low || n > high || n != math.Trunc(n) {
		return nil, fmt.Errorf("%v is not a whole number from %v to %v", data, low, high)
	}
	return data, nil
}

// refuseHCLKeys returns the errors of the keys of node that refused names:
// keys that are not merely unknown but name something the job can't ask
// for, with a message that says why.
func refuseHCLKeys(node ast.Node, refused map[string]error) error {
	var list *ast.ObjectList
	switch n := node.(type) {
	case *ast.ObjectList:
		list = n
	case *ast.ObjectType:
		list = n.List
	default:
		return fmt.Errorf("cannot check HCL keys of type %T", n)
	}

	var result error
	for _, item := range list.Items {
		key := item.Keys[0].Token.Value().(string)
		if err, ok := refused[key]; ok {
			result = multierror.Append(result, err)
		}
	}
	return result
}

// UnusedKeys returns a pretty-printed error if any `hcl:",unusedKeys"` is not empty
func unusedKeys(obj interface{}) error {
	val := reflect.ValueOf(obj)
	if val.Kind() == reflect.Ptr {
		val = reflect.Indirect(val)
	}
	return unusedKeysImpl([]string{}, val)
}

func unusedKeysImpl(path []string, val reflect.Value) error {
	stype := val.Type()
	for i := 0; i < stype.NumField(); i++ {
		ftype := stype.Field(i)
		fval := val.Field(i)
		tags := strings.Split(ftype.Tag.Get("hcl"), ",")
		name := tags[0]
		tags = tags[1:]

		if fval.Kind() == reflect.Ptr {
			fval = reflect.Indirect(fval)
		}

		// struct? recurse. Add the struct's key to the path
		if fval.Kind() == reflect.Struct {
			err := unusedKeysImpl(append([]string{name}, path...), fval)
			if err != nil {
				return err
			}
			continue
		}

		// Search the hcl tags for "unusedKeys"
		unusedKeys := false
		for _, p := range tags {
			if p == "unusedKeys" {
				unusedKeys = true
				break
			}
		}

		if unusedKeys {
			ks, ok := fval.Interface().([]string)
			if ok && len(ks) != 0 {
				ps := ""
				if len(path) > 0 {
					ps = strings.Join(path, ".") + " "
				}
				return fmt.Errorf("%sunexpected keys %s",
					ps,
					strings.Join(ks, ", "))
			}
		}
	}
	return nil
}

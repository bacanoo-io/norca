// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// variableCalls are the methods that name a variable by its path.
func variableCalls(v *Variables) map[string]func(path string) error {
	return map[string]func(path string) error{
		"PUT":       func(p string) error { _, _, err := v.Create(NewVariable(p), nil); return err },
		"PUT cas=0": func(p string) error { _, _, err := v.CheckedCreate(NewVariable(p), nil); return err },
		"GET":       func(p string) error { _, _, err := v.Read(p, nil); return err },
		"GET peek":  func(p string) error { _, _, err := v.Peek(p, nil); return err },
		"GET items": func(p string) error { _, _, err := v.GetVariableItems(p, nil); return err },
		"PUT update": func(p string) error {
			_, _, err := v.Update(NewVariable(p), nil)
			return err
		},
		"PUT cas=7": func(p string) error {
			in := NewVariable(p)
			in.ModifyIndex = 7
			_, _, err := v.CheckedUpdate(in, nil)
			return err
		},
		"DELETE":       func(p string) error { _, err := v.Delete(p, nil); return err },
		"DELETE cas=7": func(p string) error { _, err := v.CheckedDelete(p, 7, nil); return err },
	}
}

// A character of the path of a variable that has a meaning in a URL stays part
// of the path: the request names the variable the caller named, which the
// server refuses, instead of another one.
func TestVariables_PathIsEscaped(t *testing.T) {
	testutil.Parallel(t)
	c, requests := recordingServer(t, `{}`)

	query := map[string]string{"PUT": "?cas=0", "PUT cas=0": "?cas=0", "PUT cas=7": "?cas=7", "DELETE cas=7": "?cas=7"}
	for name, call := range variableCalls(c.Variables()) {
		method := map[byte]string{'P': "PUT", 'G': "GET", 'D': "DELETE"}[name[0]]
		for path, escaped := range map[string]string{
			"prod/db":         "prod/db",
			"/prod/db/":       "prod/db",
			"prod/~a-b_c":     "prod/~a-b_c",
			"prod/db#old":     "prod/db%23old",
			"prod/db?cas=1":   "prod/db%3Fcas=1",
			"prod/100%":       "prod/100%25",
			"prod/db%2Fother": "prod/db%252Fother",
		} {
			must.NoError(t, call(path), must.Sprintf("%s(%q)", name, path))
			must.Eq(t, []string{method + " /v1/var/" + escaped + query[name]}, requests(),
				must.Sprintf("%s(%q)", name, path))
		}
		for _, path := range []string{"prod/../admin", "..", "prod/./db", "prod//db"} {
			must.Error(t, call(path), must.Sprintf("%s(%q)", name, path))
			must.Len(t, 0, requests())
		}
	}
}

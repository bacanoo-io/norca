// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/stretchr/testify/assert"
)

func TestRPCCodedErrors(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		err     error
		code    int
		message string
	}{
		{
			NewErrRPCCoded(400, "a test message,here"),
			400,
			"a test message,here",
		},
		{
			NewErrRPCCodedf(500, "a test message,here %s %s", "and,here%s", "second"),
			500,
			"a test message,here and,here%s second",
		},
	}

	for _, c := range cases {
		t.Run(c.err.Error(), func(t *testing.T) {
			code, msg, ok := CodeFromRPCCodedErr(c.err)
			assert.True(t, ok)
			assert.Equal(t, c.code, code)
			assert.Equal(t, c.message, msg)
		})
	}

	negativeCases := []string{
		"random error",
		errRPCCodedErrorPrefix,
		errRPCCodedErrorPrefix + "123",
		errRPCCodedErrorPrefix + "qwer,asdf",
	}
	for _, c := range negativeCases {
		t.Run(c, func(t *testing.T) {
			_, _, ok := CodeFromRPCCodedErr(errors.New(c))
			assert.False(t, ok)
		})
	}
}

func TestRefusalOf(t *testing.T) {
	ci.Parallel(t)

	for text, expected := range map[string]error{
		"Permission denied":                            ErrPermissionDenied,
		"rpc error: rpc error: Permission denied":      ErrPermissionDenied,
		"ACL token not found":                          ErrTokenNotFound,
		"rpc error: ACL token expired":                 ErrTokenExpired,
		"failed to verify token: ACL token is invalid": ErrTokenInvalid,
		"allocation is terminal: ACL token expired":    ErrTokenExpired,
		"No cluster leader":                            nil,
		"Permission denied: rpc error: EOF":            nil,
		"could not resolve node secret: not a refusal": nil,
	} {
		t.Run(text, func(t *testing.T) {
			assert.Equal(t, expected, RefusalOf(errors.New(text)))
		})
	}
	assert.NoError(t, RefusalOf(nil))
}

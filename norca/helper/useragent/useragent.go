// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package useragent

import (
	"fmt"
	"net/http"
	"runtime"

	"github.com/bacanoo-io/norca/norca/version"
)

const (
	// Header is the User-Agent header key
	// https://www.rfc-editor.org/rfc/rfc7231#section-5.5.3
	Header = `User-Agent`
)

var (
	// norcaVersionFunc returns the Norca product version. A variable for tests.
	norcaVersionFunc = func() string {
		return version.NorcaVersion
	}

	// rt is the runtime - variable for tests.
	rt = runtime.Version()
)

// String returns the consistent user-agent string for Norca, naming the
// Norca product version and the Go runtime version, e.g.
// "Norca/0.1.0 (go1.27.3)".
func String() string {
	return fmt.Sprintf("Norca/%s (%s)", norcaVersionFunc(), rt)
}

// HeaderSetter is anything that implements SetHeaders(http.Header).
type HeaderSetter interface {
	SetHeaders(http.Header)
}

// SetHeaders configures the User-Agent http.Header for the client.
func SetHeaders(client HeaderSetter) {
	client.SetHeaders(http.Header{
		Header: []string{String()},
	})
}

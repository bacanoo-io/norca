// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package auth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func TestProviderClient_Limits(t *testing.T) {
	ci.Parallel(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
		_, _ = w.Write(make([]byte, n))
	}))
	defer srv.Close()

	client, err := NewProviderClient("")
	must.NoError(t, err)
	defer client.CloseIdleConnections()
	must.Eq(t, ProviderTimeout, client.Timeout)

	read := func(n int) (int, error) {
		resp, err := client.Get(srv.URL + "?bytes=" + strconv.Itoa(n))
		must.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		return len(body), err
	}
	for _, n := range []int{0, 1000, maxProviderAnswer} {
		got, err := read(n)
		must.NoError(t, err)
		must.Eq(t, n, got)
	}
	for _, n := range []int{maxProviderAnswer + 1, 5 * maxProviderAnswer} {
		got, err := read(n)
		must.ErrorContains(t, err, "larger than 1048576 bytes")
		must.Eq(t, maxProviderAnswer, got)
	}

	_, err = NewProviderClient("no certificate")
	must.ErrorContains(t, err, "CA certificate")
}

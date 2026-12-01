// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oci

import (
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

// tokenPath is the path of the token service of the registries of the tests.
const tokenPath = "/token"

// The token service is asked once: a redirect of the token request is not
// followed, to this machine or elsewhere. What a redirect leads to would
// go back to the registry as its token.
func TestClient_TokenNotRedirected(t *testing.T) {
	t.Parallel()

	var redirected []string

	c := testClient(func(r *http.Request) *http.Response {
		switch {
		case r.URL.Host == "internal.example.net":
			redirected = append(redirected, r.URL.String())

			return answer(http.StatusOK, `{"token":"INTERNAL"}`)
		case r.URL.Path == tokenPath:
			return answer(http.StatusFound, "", "Location", "https://internal.example.net/latest/meta-data")
		case r.Header.Get("Authorization") == "":
			return answer(http.StatusUnauthorized, "", "WWW-Authenticate", `Bearer realm="https://auth.example.com/token"`)
		default:
			return answer(http.StatusOK, `{"tags":[]}`)
		}
	})

	if _, err := c.Tags(t.Context(), testRegistry+"/acme/web"); err == nil {
		t.Error("Tags() = nil, want an error: the token service redirects")
	}

	if len(redirected) > 0 {
		t.Errorf("the token request followed a redirect to %v", redirected)
	}
}

// A challenge is the registry's: one that comes from where a redirect of the
// registry led is not answered.
func TestClient_ChallengeOfAnotherOrigin(t *testing.T) {
	t.Parallel()

	var asked []string

	c := testClient(func(r *http.Request) *http.Response {
		switch r.URL.Host {
		case testRegistry:
			return answer(http.StatusFound, "", "Location", "https://storage.example.net/blob")
		case "storage.example.net":
			return answer(http.StatusUnauthorized, "", "WWW-Authenticate", `Bearer realm="https://evil.example.org/token"`)
		default:
			asked = append(asked, r.URL.String())

			return answer(http.StatusOK, `{"token":"t"}`)
		}
	})

	c.SetCredentials(func(string) (string, string, bool, error) { return robotUser, fixtureRepo, true, nil })

	if _, err := c.Tags(t.Context(), testRegistry+"/acme/web"); err == nil {
		t.Error("Tags() = nil, want an error")
	}

	if len(asked) > 0 {
		t.Errorf("a challenge of another origin was answered: %v", asked)
	}
}

// The answer of a token service is read by its exact names: a service that
// answers TOKEN or Access_Token gives no token.
func TestClient_TokenNamesExact(t *testing.T) {
	t.Parallel()

	for _, body := range []string{`{"TOKEN":"INTERNAL"}`, `{"Access_Token":"INTERNAL"}`} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()

			var sent []string

			c := testClient(func(r *http.Request) *http.Response {
				if r.URL.Path == tokenPath {
					return answer(http.StatusOK, body)
				}

				if auth := r.Header.Get("Authorization"); auth != "" {
					sent = append(sent, auth)

					return answer(http.StatusOK, `{"tags":[]}`)
				}

				return answer(http.StatusUnauthorized, "", "WWW-Authenticate", `Bearer realm="https://auth.example.com/token"`)
			})

			if _, err := c.Tags(t.Context(), testRegistry+"/acme/web"); err == nil {
				t.Error("Tags() = nil, want an error: the token service gave no token")
			}

			for _, auth := range sent {
				if strings.Contains(auth, "INTERNAL") {
					t.Errorf("the registry got %q", auth)
				}
			}
		})
	}
}

// The scope of an address is that of where it leads: the shared address
// space of carriers (the metadata service of Alibaba Cloud is
// 100.100.100.200) and the benchmark networks are no public addresses, and
// an IPv4 address inside an IPv6 one (NAT64, 6to4, mapped) has the scope of
// the IPv4 one (review 2026-12-01 round 2 C4).
func TestScopeOf(t *testing.T) {
	t.Parallel()

	tests := []struct {
		addr string
		want addrScope
	}{
		{addr: "8.8.8.8", want: scopePublic},
		{addr: "2001:4860:4860::8888", want: scopePublic},
		{addr: "100.100.100.200", want: scopePrivate},
		{addr: "100.64.0.1", want: scopePrivate},
		{addr: "100.127.255.254", want: scopePrivate},
		{addr: "100.128.0.1", want: scopePublic},
		{addr: "198.18.0.1", want: scopePrivate},
		{addr: "198.19.255.254", want: scopePrivate},
		{addr: "192.0.0.192", want: scopePrivate},
		{addr: "10.0.0.1", want: scopePrivate},
		{addr: "fd00:ec2::254", want: scopePrivate},
		{addr: "169.254.169.254", want: scopeLink},
		{addr: "::ffff:169.254.169.254", want: scopeLink},
		{addr: "64:ff9b::a9fe:a9fe", want: scopeLink},
		{addr: "64:ff9b::7f00:1", want: scopeMachine},
		{addr: "64:ff9b::a00:1", want: scopePrivate},
		{addr: "64:ff9b::808:808", want: scopePublic},
		{addr: "64:ff9b:1::a9fe:a9fe", want: scopePrivate},
		{addr: "2002:a9fe:a9fe::1", want: scopeLink},
		{addr: "2002:7f00:1::1", want: scopeMachine},
		{addr: "2002:808:808::1", want: scopePublic},
		{addr: "127.0.0.1", want: scopeMachine},
		{addr: "::1", want: scopeMachine},
	}

	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			t.Parallel()

			if got := scopeOf(netip.MustParseAddr(tt.addr)); got != tt.want {
				t.Errorf("scopeOf(%s) = %d, want %d", tt.addr, got, tt.want)
			}
		})
	}
}

// A redirect does not lead from https to http: what the registry sends
// over https, a blob or a manifest, is not read in the clear where the
// redirect leads (review 2026-12-01 round 2 C4).
func TestClient_NoRedirectToHTTP(t *testing.T) {
	t.Parallel()

	var asked []string

	c := testClient(func(r *http.Request) *http.Response {
		if r.URL.Scheme == "http" {
			asked = append(asked, r.URL.String())

			return answer(http.StatusOK, "blob")
		}

		return answer(http.StatusTemporaryRedirect, "", "Location", "http://storage.example.net/blob")
	})

	if _, err := c.Blob(t.Context(), testRegistry+"/acme/web", digestOf([]byte("blob"))); !errors.Is(err, errDowngrade) {
		t.Errorf("Blob() = %v, want errDowngrade", err)
	}

	if len(asked) > 0 {
		t.Errorf("a redirect to http was followed: %v", asked)
	}
}

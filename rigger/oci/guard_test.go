// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oci

import (
	"net/http"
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

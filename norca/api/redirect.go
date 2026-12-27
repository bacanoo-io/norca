// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// secretHeaders are the headers of a request that hold a secret.
var secretHeaders = []string{"X-Nomad-Token", "Authorization", csiSecretsHeader, "X-Norca-Age-Identity"}

// withCheckedRedirects returns a copy of the HTTP client that follows only the
// redirects that are safe for a request to the agent.
//
// net/http repeats a PUT, POST or DELETE as a GET after a 301, 302 or 303, whose
// answer looks as if the write was done: such a redirect is an error. And
// net/http does not know that the token and the other secretHeaders are secrets:
// a request that has one does not go to another host, nor from https to http.
// To follow without them would answer another question than the caller asked, a
// list for example with what everybody may see.
func withCheckedRedirects(client *http.Client) *http.Client {
	own := client.CheckRedirect
	out := *client
	out.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// CheckRedirect replaces the limit of net/http.
		if own == nil && len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if own != nil {
			if err := own(req, via); err != nil {
				return err
			}
		}

		from := via[len(via)-1]
		if req.Method != from.Method {
			return fmt.Errorf("the %s is redirected to %s as a %s, so it would not be done; use the address of the target",
				from.Method, req.URL.Redacted(), req.Method)
		}
		if strings.EqualFold(req.URL.Hostname(), from.URL.Hostname()) &&
			(req.URL.Scheme == "https" || from.URL.Scheme != "https") {
			return nil
		}
		for _, name := range secretHeaders {
			if req.Header.Get(name) != "" {
				return fmt.Errorf("the request is redirected to %s, where the secret in its header %s must not go; use the address of the target",
					req.URL.Redacted(), name)
			}
		}
		return nil
	}
	return &out
}

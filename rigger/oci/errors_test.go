// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oci

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/rigger/internal/sameorigin"
)

const (
	// testPassword is the password of robotUser.
	testPassword = "pa55/word+"
	// image is the name of the repository of an image in the tests.
	image = "vms/debian-13"
	// signed is a part of an address that nobody else may see.
	signed = "X-Signature=s1gned"
)

// secretToken is the token that the raw registry gives.
const secretToken = "t0ken"

// rawAnswers are answers of a registry that repeats what it was asked with. Go
// can't write them, but any other program can.
var rawAnswers = map[string]string{
	"no HTTP":                    "%s\r\n\r\n",
	"no status":                  "HTTP/1.1 %s\r\n\r\n",
	"another protocol":           "%s 200 OK\r\n\r\n",
	"a header without a name":    "HTTP/1.1 200 OK\r\n%s\r\n\r\n",
	"a length that is none":      "HTTP/1.1 200 OK\r\nContent-Length: %s\r\n\r\n",
	"an encoding that is none":   "HTTP/1.1 200 OK\r\nTransfer-Encoding: %s\r\n\r\n",
	"a chunk that is none":       "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n%s\r\n",
	"a trailer that is none":     "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n%s\r\n\r\n",
	"a type in the list":         "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n{\"tags\":\"%s\"}",
	"a redirect to a path":       "HTTP/1.1 307 x\r\nLocation: http://127.0.0.1:1/%s\r\nContent-Length: 0\r\n\r\n",
	"a redirect to a user":       "HTTP/1.1 307 x\r\nLocation: http://%s@127.0.0.1:1/\r\nContent-Length: 0\r\n\r\n",
	"a redirect to a scheme":     "HTTP/1.1 307 x\r\nLocation: %s://127.0.0.1:1/\r\nContent-Length: 0\r\n\r\n",
	"a redirect to a port":       "HTTP/1.1 307 x\r\nLocation: http://127.0.0.1:%s/\r\nContent-Length: 0\r\n\r\n",
	"a redirect to a host":       "HTTP/1.1 307 x\r\nLocation: http://%s /\r\nContent-Length: 0\r\n\r\n",
	"an upload to a scheme":      "HTTP/1.1 202 x\r\nLocation: %s://127.0.0.1:1/\r\nContent-Length: 0\r\n\r\n",
	"an upload to a port":        "HTTP/1.1 202 x\r\nLocation: http://127.0.0.1:%s/\r\nContent-Length: 0\r\n\r\n",
	"an upload to a path":        "HTTP/1.1 202 x\r\nLocation: http://127.0.0.1:1/%s\r\nContent-Length: 0\r\n\r\n",
	"a login of an unknown kind": "HTTP/1.1 401 x\r\nWWW-Authenticate: %s x\r\nContent-Length: 0\r\n\r\n",
	"a realm of a scheme":        "HTTP/1.1 401 x\r\nWWW-Authenticate: Bearer realm=\"%s://a\"\r\nContent-Length: 0\r\n\r\n",
	"a realm of a host":          "HTTP/1.1 401 x\r\nWWW-Authenticate: Bearer realm=\"http://%s/\"\r\nContent-Length: 0\r\n\r\n",
	"a realm that is not here":   "HTTP/1.1 401 x\r\nWWW-Authenticate: Bearer realm=\"http://127.0.0.1:1/%s\"\r\nContent-Length: 0\r\n\r\n",
}

// rawRegistry answers each request that has a login with an answer of
// rawAnswers. It asks for a login with its challenge first. It is a token
// service itself, or gives a token without a question.
func rawRegistry(t *testing.T, service bool, challenge, format string) string {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	host := ln.Addr().String()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			go func() {
				defer conn.Close() //nolint:errcheck // a test server

				req, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}

				_, sent, _ := strings.Cut(req.Header.Get("Authorization"), " ")

				switch {
				case req.URL.Path == tokenPath && !service:
					_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: %d\r\n\r\n{\"token\":%q}",
						len(secretToken)+12, secretToken)
				case sent == "":
					_, _ = fmt.Fprintf(conn, "HTTP/1.1 401 x\r\nConnection: close\r\nWWW-Authenticate: "+challenge+"\r\nContent-Length: 0\r\n\r\n", host)
				default:
					_, _ = fmt.Fprintf(conn, format, sent)
				}
			}()
		}
	}()

	return host
}

// secrets is what no error may have.
func secrets() []string {
	return []string{testPassword, url.QueryEscape(testPassword), secretToken, base64.StdEncoding.EncodeToString([]byte(robotUser + ":" + testPassword))}
}

func checkErrors(t *testing.T, errs map[string]error) {
	t.Helper()

	failed := 0

	for call, err := range errs {
		if err == nil {
			continue
		}

		failed++

		for e := err; e != nil; e = errors.Unwrap(e) {
			for _, secret := range secrets() {
				if text := fmt.Sprintf("%v %+v %#v", e, e, e); strings.Contains(text, secret) {
					t.Errorf("%s: the error has %q: %s", call, secret, text)
				}
			}
		}
	}

	if failed == 0 {
		t.Error("no call failed")
	}
}

// No part of an answer that repeats the login is in an error, whatever part it
// is.
func TestClient_RawAnswers(t *testing.T) {
	t.Parallel()

	for kind, challenge := range map[string]string{"basic": "Basic%.0s", "bearer": `Bearer realm="http://%s/token"`} { //nolint:gosec // these are no credentials
		for name, format := range rawAnswers {
			t.Run(kind+": "+name, func(t *testing.T) {
				t.Parallel()

				host := rawRegistry(t, false, challenge, format)
				c := NewClient()
				c.SetCredentials(func(string) (string, string, bool, error) { return robotUser, testPassword, true, nil })

				checkErrors(t, everyCall(t, c, host))
			})
		}
	}
}

// The token service gets the password, and repeats it.
func TestClient_RawTokenService(t *testing.T) {
	t.Parallel()

	for name, format := range rawAnswers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			service := rawRegistry(t, true, "Basic%.0s", format)
			host := rawRegistry(t, false, `Bearer realm="http://`+service+`/token"%.0s`, "%.0s")
			c := NewClient()
			c.SetCredentials(func(string) (string, string, bool, error) { return robotUser, testPassword, true, nil })

			checkErrors(t, everyCall(t, c, host))
		})
	}
}

// failing is a transport without an answer.
type failing struct{ err error }

func (f failing) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_ = r.Body.Close()
	}

	return nil, f.err
}

// An error without an answer still says what is wrong, and who has the cache
// still knows whether a connection was made.
func TestClient_ReasonOfNoAnswer(t *testing.T) {
	t.Parallel()

	_, slow := (&net.Dialer{Deadline: time.Now().Add(-time.Hour)}).DialContext(t.Context(), "tcp", "127.0.0.1:1")
	dial := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }
	wrong := func(err error) error { return &tls.CertificateVerificationError{Err: err} }
	names := &x509.Certificate{DNSNames: []string{secretToken}}

	tests := []struct {
		name     string
		err      error
		expected error
		dial     bool
	}{
		{name: "no name", err: dial(&net.DNSError{Name: secretToken, IsNotFound: true}), expected: errNoHost, dial: true},
		{name: "no answer for the name", err: dial(&net.DNSError{Name: secretToken, Err: secretToken}), expected: errNoName, dial: true},
		{name: "nothing listens", err: dial(syscall.ECONNREFUSED), expected: syscall.ECONNREFUSED, dial: true},
		{name: "behind a proxy", err: &net.OpError{Op: "proxyconnect", Err: dial(syscall.ECONNREFUSED)}, expected: syscall.ECONNREFUSED, dial: true},
		{name: "a dial that is slow", err: slow, expected: context.DeadlineExceeded, dial: true},
		{name: "a name server that is slow", err: dial(&net.DNSError{Name: secretToken, IsTimeout: true}), expected: slowError{}, dial: true},
		{name: "a kernel that gives up", err: dial(syscall.ETIMEDOUT), expected: syscall.ETIMEDOUT, dial: true},
		{name: "a slow answer", err: os.ErrDeadlineExceeded, expected: slowError{}},
		{name: "an address nearer", err: dial(errNearer), expected: errNearer, dial: true},
		{name: "a connection that ended", err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}, expected: syscall.ECONNRESET},
		{name: "an answer that ended", err: io.EOF, expected: io.ErrUnexpectedEOF},
		{name: "an alert", err: &net.OpError{Op: "remote error", Err: errors.New(secretToken)}, expected: errTLS},
		{name: "http for https", err: http.ErrSchemeMismatch, expected: http.ErrSchemeMismatch},
		{name: "an unknown authority", err: wrong(x509.UnknownAuthorityError{Cert: names}), expected: errAuthority},
		{name: "another name", err: wrong(x509.HostnameError{Certificate: names, Host: secretToken}), expected: errOtherName},
		{name: "expired", err: wrong(x509.CertificateInvalidError{Reason: x509.Expired, Detail: secretToken}), expected: errExpired},
		{name: "invalid", err: wrong(x509.CertificateInvalidError{Reason: x509.NotAuthorizedToSign, Detail: secretToken}), expected: errCertificate},
		{name: "a certificate with another error", err: wrong(errors.New(secretToken)), expected: errCertificate},
		{name: "this machine", err: errLocal, expected: errLocal},
		{name: "too many redirects", err: sameorigin.ErrRedirects, expected: sameorigin.ErrRedirects},
		{name: "anything else", err: errors.New(secretToken), expected: errAnswer},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewClient()
			c.http.Transport = failing{tt.err}

			errs := everyCall(t, c, testRegistry)
			checkErrors(t, errs)

			err := errs["tags"]
			if !errors.Is(err, tt.expected) || !errors.Is(err, ErrRegistry) || !strings.Contains(err.Error(), testRegistry) {
				t.Errorf("Tags() = %v, want %v of the registry", err, tt.expected)
			}

			if ended := errors.Is(tt.err, context.DeadlineExceeded); errors.Is(err, context.DeadlineExceeded) != ended {
				t.Errorf("Tags() = %#v: it is the end of a request: %v, want %v", err, !ended, ended)
			}

			op := (*net.OpError)(nil)
			if made := errors.As(err, &op) && op.Op == "dial"; made != tt.dial {
				t.Errorf("Tags() = %#v: it says that a dial failed: %v, want %v", err, made, tt.dial)
			}
		})
	}
}

// A request that its caller ended is the error of the context.
func TestClient_EndOfTheCaller(t *testing.T) {
	t.Parallel()

	c := NewClient()
	c.http.Transport = failing{errors.New(secretToken)}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := c.Tags(ctx, testRegistry+"/"+image); !errors.Is(err, context.Canceled) {
		t.Errorf("Tags() = %v, want context.Canceled", err)
	}

	ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Hour))
	defer cancel()

	if _, err := c.Tags(ctx, testRegistry+"/"+image); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Tags() = %v, want context.DeadlineExceeded", err)
	}
}

func TestOfRegistry_NoAddress(t *testing.T) {
	t.Parallel()

	_, err := ofRegistry(testRegistry, "https://storage.example.net:"+secretToken+"/")
	if !errors.Is(err, errAddress) || strings.Contains(err.Error(), secretToken) {
		t.Errorf("ofRegistry() = %v, want errAddress", err)
	}
}

// Who reads that something is wrong elsewhere must not look at the registry.
func TestClient_ErrorOfAnotherAddress(t *testing.T) {
	t.Parallel()

	c := testClient(func(r *http.Request) *http.Response {
		if r.URL.Host == testRegistry {
			return answer(http.StatusTemporaryRedirect, "", "Location", "https://storage.example.net/blob?"+signed)
		}

		return nil
	})

	_, err := c.Tags(t.Context(), testRegistry+"/"+image)
	if err == nil || !strings.Contains(err.Error(), "an address that it leads to") || strings.Contains(err.Error(), "storage") {
		t.Errorf("Tags() = %v, want that another address has no answer, and not which", err)
	}
}

// everyCall calls each function that sends a request to the registry host.
func everyCall(t *testing.T, c *Client, host string) map[string]error {
	t.Helper()

	repository := host + "/" + image
	errs := map[string]error{}

	_, errs["blob"] = c.Blob(t.Context(), repository, digestOf([]byte("disk")))
	_, errs["tags"] = c.Tags(t.Context(), repository)
	_, _, errs["resolve"] = c.Resolve(t.Context(), repository, "1.0.0")
	_, errs["push"] = c.Push(t.Context(), repository, Module{Name: "m", Version: "1.0.0"}, []byte("layer"))
	errs["push blob"] = c.pushBlob(t.Context(), repository, []byte("disk"))

	return errs
}

// The query of the next page of a list is of the registry too, and so are the
// words of a status.
func TestClient_ErrorsHoldNoSecret(t *testing.T) {
	t.Parallel()

	for name, rt := range map[string]roundTrip{
		"in the link to the next page": func(r *http.Request) *http.Response {
			if r.URL.RawQuery != "" {
				return answer(http.StatusTeapot, "")
			}

			return answer(http.StatusOK, "{}", "Link", "<"+r.URL.Path+"?last="+secretToken+`>; rel="next"`)
		},
		"in a link that is none": func(*http.Request) *http.Response {
			return answer(http.StatusOK, "{}", "Link", "<https://"+secretToken+`/>; rel="next"`)
		},
		"in the status": func(*http.Request) *http.Response {
			resp := answer(http.StatusTeapot, "")
			resp.Status = "418 " + secretToken

			return resp
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			checkErrors(t, everyCall(t, testClient(rt), testRegistry))
		})
	}
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// answerBody is the body of an answer. It notes that it was closed.
type answerBody struct {
	io.Reader
	closed bool
}

func (b *answerBody) Close() error {
	b.closed = true
	return nil
}

// roundTripper answers every request.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// answeringClient returns a client that gets the same answer to every request.
func answeringClient(t *testing.T, status int, header http.Header, body io.ReadCloser) *Client {
	t.Helper()
	conf := DefaultConfig()
	conf.HttpClient = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: header, Request: r, Body: body, ContentLength: -1}, nil
	})}
	c, err := NewClient(conf)
	must.NoError(t, err)
	return c
}

// A connection is free for the next request only when the body of the answer
// is closed.
func TestClient_ClosesBody(t *testing.T) {
	testutil.Parallel(t)

	for name, tc := range map[string]struct {
		status int
		header http.Header
		body   string
		call   func(c *Client) error
		err    string
	}{
		"deleted variable": {
			status: http.StatusNoContent,
			call:   func(c *Client) error { _, err := c.Variables().Delete("a", nil); return err },
		},
		"deleted variable with a check": {
			status: http.StatusNoContent,
			call:   func(c *Client) error { _, err := c.Variables().CheckedDelete("a", 3, nil); return err },
		},
		"conflict of a deleted variable": {
			status: http.StatusConflict,
			body:   `{"Path":"a","ModifyIndex":7}`,
			call:   func(c *Client) error { _, err := c.Variables().CheckedDelete("a", 3, nil); return err },
			err:    "cas conflict",
		},
		"not the gzip that the header says": {
			status: http.StatusOK,
			header: http.Header{"Content-Encoding": {"gzip"}},
			body:   "this is not compressed",
			call:   func(c *Client) error { _, _, err := c.Jobs().List(nil); return err },
			err:    "gzip: invalid header",
		},
		"metrics": {
			status: http.StatusOK,
			body:   "{}",
			call:   func(c *Client) error { _, err := c.Operator().Metrics(nil); return err },
		},
		"profile": {
			status: http.StatusOK,
			body:   "x",
			call:   func(c *Client) error { _, err := c.Agent().Lookup("goroutine", PprofOptions{}, nil); return err },
		},
		"snapshot with an unknown digest": {
			status: http.StatusOK,
			header: http.Header{"Digest": {"crc32=AAAA"}},
			body:   "x",
			call:   func(c *Client) error { _, err := c.Operator().Snapshot(nil); return err },
			err:    `unsupported digest algorithm "crc32"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			body := &answerBody{Reader: strings.NewReader(tc.body)}
			err := tc.call(answeringClient(t, tc.status, tc.header, body))
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, tc.err)
			}
			must.True(t, body.closed)
		})
	}
}

type failingCloser struct {
	err    error
	closed bool
}

func (c *failingCloser) Close() error {
	c.closed = true
	return c.err
}

// One that fails does not keep the others open.
func TestMultiCloser_Close(t *testing.T) {
	testutil.Parallel(t)

	broken := errors.New("broken stream")
	first, second := &failingCloser{err: broken}, &failingCloser{}
	err := (&multiCloser{inorderClose: []io.Closer{first, second}}).Close()
	must.ErrorIs(t, err, broken)
	must.True(t, first.closed)
	must.True(t, second.closed)
}

// An answer whose body cannot be read has the text of its status too.
func TestUnexpectedResponseError_StatusText(t *testing.T) {
	testutil.Parallel(t)

	must.Eq(t, "Forbidden", newUnexpectedResponseError(fromStatusCode(http.StatusForbidden)).StatusText())
	must.Eq(t, "unknown status code", newUnexpectedResponseError(fromStatusCode(999)).StatusText())
}

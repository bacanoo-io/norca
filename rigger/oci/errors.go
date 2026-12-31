// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oci

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"

	"github.com/bacanoo-io/norca/rigger/internal/sameorigin"
)

// A registry can write what it was asked with, the password or the token too,
// into every part of its answer, and the errors of net/http repeat such parts.
// So an error of this package has no text of an answer and no address that a
// registry leads to: exchange names the kind of an error of net/http, and what
// the client finds wrong in an answer it says in its own words.

// The kinds of errors of an exchange that no other package has a value for.
var (
	errAddress     = errors.New("the registry leads to an address that is none")
	errAnswer      = errors.New("there is no answer that can be read")
	errClosed      = fmt.Errorf("the connection ended too early: %w", io.ErrUnexpectedEOF)
	errNoHost      = errors.New("no such host")
	errNoName      = errors.New("the name of the host can't be resolved")
	errTLS         = errors.New("the other side refuses the TLS connection")
	errCertificate = errors.New("the certificate can't be verified")
	errAuthority   = errors.New("the certificate is of an unknown authority")
	errOtherName   = errors.New("the certificate is for another name")
	errExpired     = errors.New("the certificate has expired or is not valid yet")
)

// statusError is the status of an answer, without the words that the registry
// sent with it.
type statusError int

func (e statusError) Error() string {
	return strings.TrimSpace(strconv.Itoa(int(e)) + " " + http.StatusText(int(e)))
}

// slowError is the error of an exchange that took too long. It is a
// context.DeadlineExceeded only if the error of net/http was one: a name server
// that does not answer is none, and tells the cache that there is no network.
type slowError struct{ deadline bool }

func (slowError) Error() string          { return "no answer in time" }
func (slowError) Timeout() bool          { return true }
func (slowError) Temporary() bool        { return true }
func (e slowError) Is(target error) bool { return e.deadline && target == context.DeadlineExceeded }

// exchange sends a request to the registry host, or to where it leads. Each
// request of the client goes through here: neither the error nor one of the
// reading of the answer has a text of the answer.
func exchange(hc *http.Client, host string, req *http.Request) (*http.Response, error) {
	resp, err := hc.Do(req)
	if err != nil {
		return nil, exchangeError(req, host, err)
	}

	resp.Body = &answerBody{ReadCloser: resp.Body, ctx: req.Context()}

	return resp, nil
}

// exchangeError is the error of a request without an answer. It names the
// registry only: the address that it leads to can be signed.
func exchangeError(req *http.Request, host string, err error) error {
	at, asked := "", req.URL.String()

	if failed := (*url.Error)(nil); errors.As(err, &failed) {
		asked = failed.URL
	}

	if own, parseErr := ofRegistry(host, asked); parseErr != nil || !own {
		at = " an address that it leads to:"
	}

	return fmt.Errorf("%w: %s:%s %w", ErrRegistry, host, at, reason(req.Context(), err))
}

// reason is an error of net/http without a text that can come from an answer.
// It is still known whether no connection was made (net.OpError of a dial).
func reason(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	kind, proxy := kindOf(err), false

	for op := (*net.OpError)(nil); errors.As(err, &op); err = op.Err {
		if op.Op == "dial" {
			kind = &net.OpError{Op: op.Op, Net: "tcp", Err: kind}

			break
		}

		proxy = proxy || op.Op == opProxy || op.Op == opSocks
	}

	if proxy {
		return fmt.Errorf("the proxy: %w", kind)
	}

	return kind
}

// kindOf is the kind of an error of net/http. One that is not known is only an
// answer that can't be read.
func kindOf(err error) error {
	for _, known := range []error{errLocal, errDowngrade, errNearer, errProxyAddress, sameorigin.ErrRedirects, http.ErrSchemeMismatch, context.Canceled} {
		if errors.Is(err, known) {
			return known
		}
	}

	var (
		errno   syscall.Errno
		timeout net.Error
		name    *net.DNSError
		refusal refusalError
	)

	switch {
	case errors.As(err, &refusal):
		return refusal
	case errors.As(err, &errno):
		return errno
	case errors.As(err, &timeout) && timeout.Timeout():
		return slowError{deadline: errors.Is(err, context.DeadlineExceeded)}
	case errors.As(err, &name) && name.IsNotFound:
		return errNoHost
	case name != nil:
		return errNoName
	default:
		return answerKind(err)
	}
}

// answerKind is kindOf for a connection that was made.
func answerKind(err error) error {
	op := (*net.OpError)(nil)

	switch {
	case errors.As(err, &op) && op.Op == "remote error":
		return errTLS
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errClosed
	case op != nil && op.Op == opSocks:
		return errProxyRefuses
	default:
		return certificateKind(err)
	}
}

// certificateKind is kindOf for a certificate, whose names are of who made it.
func certificateKind(err error) error {
	var (
		authority x509.UnknownAuthorityError
		name      x509.HostnameError
		invalid   x509.CertificateInvalidError
		other     *tls.CertificateVerificationError
	)

	switch {
	case errors.As(err, &authority):
		return errAuthority
	case errors.As(err, &name):
		return errOtherName
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return errExpired
	case errors.As(err, &invalid), errors.As(err, &other):
		return errCertificate
	default:
		return errAnswer
	}
}

// answerBody is the body of an answer. Its framing and its trailers are of the
// registry, and an error of the reading repeats them.
type answerBody struct {
	io.ReadCloser

	ctx context.Context //nolint:containedctx // of the request, which the reading ends with
}

// Read reads the body.
func (b *answerBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF { //nolint:errorlint // the end is io.EOF itself
		err = reason(b.ctx, err)
	}

	return n, err
}

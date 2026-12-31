// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/hashicorp/go-cleanhttp"
	"github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/helper/useragent"
)

const (
	pieceSize    = 1 << 20
	maxRedirects = 10

	// stepSize is how much space a file without a length takes at a time.
	stepSize = 64 << 20

	progressEvery = time.Second
)

// webError is an error of our own. Its text has no part of an address in it.
type webError string

func (e webError) Error() string { return string(e) }

const (
	errSlow     = webError("the server is too slow: it needs more than a minute for its answer or for 1 MiB")
	errNotHTTPS = webError("the address is not https")
)

func newWebClient() *http.Client {
	transport := cleanhttp.DefaultTransport()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(next *http.Request, before []*http.Request) error {
			switch {
			case next.URL.Scheme != "https":
				return webError("the server redirects to an address that is not https")
			case len(before) > maxRedirects:
				return webError(fmt.Sprintf("there are more than %d redirects", maxRedirects))
			}
			// The next server would learn the whole address of this one.
			next.Header.Del("Referer")
			return nil
		},
	}
}

// download writes the file of the source to the path of b, and returns without an
// error only if it has the digest of the source.
func (s *Store) download(l *load, b *booking) (err error) {
	address, err := url.Parse(l.src.URL)
	if err != nil {
		return webError("the source has something that is not an address")
	}
	if address.Scheme != "https" {
		return lasting(errNotHTTPS)
	}

	ctx, cancel := context.WithCancelCause(l.ctx)
	defer cancel(nil)
	patience := time.AfterFunc(s.sys.patience, func() { cancel(errSlow) })
	defer patience.Stop()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return explain(ctx, err)
	}
	// The digest is that of the file as it is. Without this header net/http would ask
	// for a compressed one and unpack it.
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set(useragent.Header, useragent.String())
	answer, err := s.sys.web.Do(request)
	if err != nil {
		return explain(ctx, err)
	}
	defer answer.Body.Close()

	length := answer.ContentLength // below 0 if the server does not say it
	switch encoding := answer.Header.Get("Content-Encoding"); {
	case answer.StatusCode != http.StatusOK:
		return fmt.Errorf("the server answers %d %s", answer.StatusCode, http.StatusText(answer.StatusCode))
	case encoding != "" && encoding != "identity":
		return errors.New("the server sends the file compressed, and its digest would not fit")
	case length > s.maxCache:
		return lasting(fmt.Errorf("the file has %s, and max_size of the image cache is %s", human(length), human(s.maxCache)))
	}
	l.whole = length >= 0 || answer.ProtoMajor > 1 || len(answer.TransferEncoding) > 0
	if length > 0 {
		patience.Stop()
		if err := s.bookFile(ctx, l, b, length, length); err != nil {
			return err
		}
	}

	file, err := os.OpenFile(b.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	sum := sha256.New()
	err = s.receive(ctx, l, b, answer.Body, length, io.MultiWriter(file, sum), patience)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return l.wrongFile(checkSum(sum, l.digest))
}

// wrongFile is for an error of the content. An old server only closes the connection at
// the end of a file. So the file can be one that was cut off, and the next try can work.
func (l *load) wrongFile(err error) error {
	if err == nil || !l.whole {
		return err
	}
	return lasting(err)
}

// receive copies a file in pieces. The server has the time of patience for each of
// them, and our own disk can take longer.
func (s *Store) receive(ctx context.Context, l *load, b *booking, from io.Reader, length int64, to io.Writer, patience *time.Timer) error {
	var got int64
	shown := time.Now()
	buf := make([]byte, pieceSize)
	for piece := buf[:headSize]; ; piece = buf {
		patience.Reset(s.sys.patience)
		n, readErr := fill(from, piece)
		patience.Stop()
		if ctx.Err() != nil {
			// The file can seem to end here, because the server saw that nobody reads.
			return context.Cause(ctx)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			of := ""
			if length > 0 {
				of = " of " + human(length)
			}
			return fmt.Errorf("the connection ended after %s%s: %w", human(got+int64(n)), of, explain(ctx, readErr))
		}

		if got == 0 {
			virtual, err := sizeInHeader(piece[:n], l.src.Format, length)
			if err != nil {
				return l.wrongFile(err)
			}
			s.update(l, func(now *status) { now.virtual = virtual })
		}
		got += int64(n)
		if got > s.maxCache {
			return lasting(fmt.Errorf("the file has more than %s, and that is max_size of the image cache", human(s.maxCache)))
		}
		if got > b.bytes {
			if err := s.bookFile(ctx, l, b, got, min(got+stepSize, s.maxCache)); err != nil {
				return err
			}
		}
		if _, err := to.Write(piece[:n]); err != nil {
			return err
		}
		if err := s.sys.step("load-write"); err != nil {
			return err
		}
		metrics.IncrCounter([]string{"client", "vm", "image_bytes"}, float32(n))

		if readErr != nil {
			// A file without a length can have more space than it needs.
			return s.bookFile(ctx, l, b, got, got)
		}
		if time.Since(shown) >= progressEvery {
			shown = time.Now()
			text := fmt.Sprintf("loading the image %s: %s", l.src.Name, human(got))
			if length > 0 {
				text += " of " + human(length)
			}
			s.update(l, func(now *status) { now.text = text })
		}
	}
}

// bookFile books the space for the file that comes. The server has no part in how long
// this takes.
func (s *Store) bookFile(ctx context.Context, l *load, b *booking, least, wanted int64) error {
	before, waits := "", false
	tell := func(reason string) {
		s.update(l, func(now *status) {
			before, waits = now.text, true
			now.text = "the image " + l.src.Name + " waits for space, because " + reason
		})
	}
	err := s.whenSpace(ctx, tell, func() error { return s.book(ctx, b, least, wanted, wanted) })
	if waits {
		s.update(l, func(now *status) { now.text = before })
	}
	return err
}

// fill reads until the piece is full. Other than io.ReadFull, it returns the error
// of the reader as it is.
func fill(from io.Reader, piece []byte) (n int, err error) {
	for n < len(piece) && err == nil {
		var more int
		more, err = from.Read(piece[n:])
		n += more
	}
	return n, err
}

func checkSum(sum hash.Hash, digest string) error {
	if got := hex.EncodeToString(sum.Sum(nil)); got != digest {
		return fmt.Errorf("the server has another file: its digest is %s%s, and the image has %s%s",
			digestPrefix, got, digestPrefix, digest)
	}
	return nil
}

// explain makes an error that users can see. The errors of net/http often have an
// address in them, of a request, a redirect or a proxy, and an address can have a
// password. So only errors that are known to have none keep their text. A name of a
// host can be in them.
func explain(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if own, ok := errors.AsType[webError](err); ok {
		return own
	}
	if e, ok := errors.AsType[*net.OpError](err); ok {
		return webError(e.Error())
	}
	if e, ok := errors.AsType[*net.DNSError](err); ok {
		return webError(e.Error())
	}
	if e, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return webError(e.Error())
	}
	if e, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return webError(e.Error())
	}
	if e, ok := errors.AsType[tls.AlertError](err); ok {
		return webError(e.Error())
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return webError("the server closed the connection")
	}
	for inner := errors.Unwrap(err); inner != nil; inner = errors.Unwrap(err) {
		err = inner
	}
	return webError(fmt.Sprintf("the request failed. The reason is not shown, because it can have a part of the address in it (%T)", err))
}

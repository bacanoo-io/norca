// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/useragent"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// endless sends until the client goes, and closes ended then.
func endless(ended chan struct{}) http.HandlerFunc {
	return func(rw http.ResponseWriter, _ *http.Request) {
		defer close(ended)
		for piece := bytes.Repeat([]byte{1}, 64<<10); ; {
			if _, err := rw.Write(piece); err != nil {
				return
			}
		}
	}
}

// halfAnswer says ten bytes, and ends the connection after one when open is closed.
func halfAnswer(open chan struct{}) http.HandlerFunc {
	return func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Length", "10")
		_, _ = rw.Write([]byte("i"))
		rw.(http.Flusher).Flush()
		<-open
		panic(http.ErrAbortHandler)
	}
}

func TestCache_OnlyHTTPS(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	image := []byte("image")
	var asked atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = rw.Write(image)
	}))
	defer plain.Close()

	src := setup.web.source("/debian", image)
	setup.web.handle("/debian", func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, plain.URL, http.StatusFound)
	})
	must.ErrorContains(t, s.Image(t.Context(), request("vm", src, GiB)), "not https")

	src.URL = plain.URL
	must.ErrorContains(t, s.Image(t.Context(), request("vm", src, GiB)), "not https")
	must.Zero(t, asked.Load())
	nothingLeft(t, s)
}

// A redirect to another server is followed, and that one does not learn from where
// it comes: an address can have a password in it.
func TestDownload_Redirect(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	image := []byte("image")
	var seen http.Header
	mirror := newWeb(t)
	mirror.handle("/mirror", func(rw http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		_, _ = rw.Write(image)
	})
	setup.web.handle("/debian", func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, mirror.URL+"/mirror", http.StatusFound)
	})
	src := setup.web.source("/debian", image)
	src.URL += "?token=5ecret"
	must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
	must.Eq(t, "", seen.Get("Referer"))
	must.Eq(t, "identity", seen.Get("Accept-Encoding"))
	must.Eq(t, useragent.String(), seen.Get("User-Agent"))

	setup.web.handle("/round", func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, "/round", http.StatusFound)
	})
	src = setup.web.source("/round", []byte("other"))
	must.ErrorContains(t, s.Image(t.Context(), request("vm", src, GiB)), "more than 10 redirects")
	must.Eq(t, 11, setup.web.asked("/round"))
}

func TestDownload_BadAnswers(t *testing.T) {
	parallel(t)
	image := []byte("image")
	open := make(chan struct{})
	close(open)
	for _, tc := range []struct {
		name  string
		serve http.HandlerFunc
		text  string
	}{
		{"no such file", http.NotFound, "404 Not Found"},
		{"a part", func(rw http.ResponseWriter, _ *http.Request) {
			rw.WriteHeader(http.StatusPartialContent)
			_, _ = rw.Write(image)
		}, "206 Partial Content"},
		{"shorter than it says", halfAnswer(open), "the connection ended after 1 B of 10 B"},
		{"empty", func(http.ResponseWriter, *http.Request) {}, "is empty"},
		// The digest is that of the file, so it would not fit anyway.
		{"compressed on the way", func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(rw)
			_, _ = z.Write(image)
			_ = z.Close()
		}, "sends the file compressed"},
		{"a page instead of an image", func(rw http.ResponseWriter, _ *http.Request) {
			_, _ = rw.Write([]byte("<html>please log in</html>"))
		}, "not a qcow2 image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newSetup(t)
			s := setup.open(t)
			setup.web.handle("/debian", tc.serve)
			src := setup.web.source("/debian", image)
			src.Format = "qcow2"
			must.ErrorContains(t, s.Image(t.Context(), request("vm", src, GiB)), tc.text)
			must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "images")))
			nothingLeft(t, s)
		})
	}
}

// A file without a length takes its space in steps, and the pool can be too small.
func TestDownload_NoLength(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.space.other.total = 100 * MiB
	s := setup.open(t)
	image := content("debian", 3*MiB)
	setup.web.handle("/debian", func(rw http.ResponseWriter, _ *http.Request) {
		rw.(http.Flusher).Flush()
		_, _ = rw.Write(image)
	})
	must.NoError(t, s.Image(t.Context(), request("vm", setup.web.source("/debian", image), 50*MiB)))
	s.Release("vm") // it needs no space for its disk any more

	ended := make(chan struct{})
	setup.web.handle("/endless", endless(ended))
	err := s.Image(t.Context(), request("vm2", setup.web.source("/endless", nil), 50*MiB))
	must.ErrorIs(t, err, ErrNoSpace)
	<-ended
	nothingLeft(t, s)

	// With a length it is known before the file comes.
	src, _, gone := setup.web.gate("/long", content("long", 60*MiB), 1)
	must.ErrorIs(t, s.Image(t.Context(), request("vm2", src, 50*MiB)), ErrNoSpace)
	<-gone
	nothingLeft(t, s)
}

// The time is that of the bubble, so the test needs none.
func TestDownload_SlowServer(t *testing.T) {
	parallel(t)
	image := content("debian", 3*MiB)
	for _, tc := range []struct {
		name  string
		serve http.HandlerFunc
		slow  bool
		disk  time.Duration // for one write
	}{
		{"no answer", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, true, 0},
		{"it stops after a part", func(rw http.ResponseWriter, r *http.Request) {
			_, _ = rw.Write(image[:2*MiB])
			rw.(http.Flusher).Flush()
			<-r.Context().Done()
		}, true, 0},
		{"one byte a second", func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Length", fmt.Sprint(len(image)))
			for i := 0; i < len(image) && r.Context().Err() == nil; i++ {
				_, _ = rw.Write(image[i : i+1])
				rw.(http.Flusher).Flush()
				time.Sleep(time.Second)
			}
		}, true, 0},
		{"slow, but not too slow", func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Length", fmt.Sprint(len(image)))
			for rest := image; len(rest) > 0; {
				n := min(len(rest), 256<<10)
				_, _ = rw.Write(rest[:n])
				rw.(http.Flusher).Flush()
				rest = rest[n:]
				time.Sleep(10 * time.Second)
			}
		}, false, 0},
		// It is not the server that is slow.
		{"our disk is slow", func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Length", fmt.Sprint(len(image)))
			_, _ = rw.Write(image)
		}, false, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newSetup(t)
			synctest.Test(t, func(t *testing.T) {
				server := httptest.NewTestServer(t, tc.serve)
				client := newWebClient()
				client.Transport = server.Client().Transport
				setup.sys.web = client
				setup.sys.step = func(name string) error {
					if name == "load-write" {
						time.Sleep(tc.disk)
					}
					return nil
				}
				s := setup.open(t)
				src := setup.web.source("/debian", image)
				src.URL = "https://images.example.com/debian"
				begin := time.Now()
				r := request("vm", src, GiB)
				var texts []string
				r.Progress = func(text string) { texts = append(texts, text) }
				err := s.Image(t.Context(), r)
				if !tc.slow {
					must.NoError(t, err)
					must.Greater(t, time.Minute, time.Since(begin))
					if tc.disk > 0 {
						return
					}
					must.Eq(t, []string{
						"loading the image company/debian",
						"loading the image company/debian: 1.0 MiB of 3.0 MiB",
						"loading the image company/debian: 2.0 MiB of 3.0 MiB",
						"converting the image company/debian",
					}, texts)
					return
				}
				must.ErrorContains(t, err, "too slow")
				must.LessEq(t, 2*time.Minute, time.Since(begin))
				nothingLeft(t, s)
			})
		})
	}
}

// An address can have a password in it, also that of a redirect or of a proxy.
func TestDownload_AddressStaysSecret(t *testing.T) {
	parallel(t)
	const secret = "5ecret"
	redirect := func(to string) http.HandlerFunc {
		return func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Location", to)
			rw.WriteHeader(http.StatusFound)
		}
	}
	for _, tc := range []struct {
		name  string
		serve http.HandlerFunc
		with  func(t *testing.T, setup *setup, address *url.URL)
	}{
		{name: "it works", serve: func(rw http.ResponseWriter, _ *http.Request) { _, _ = rw.Write([]byte("image")) }},
		{name: "refused", serve: func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusForbidden) }},
		{name: "wrong digest", serve: func(rw http.ResponseWriter, _ *http.Request) { _, _ = rw.Write([]byte("other")) }},
		{name: "broken off", serve: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		{name: "redirect without https", serve: redirect("http://u:" + secret + "@example.com/" + secret)},
		{name: "redirect that is no address", serve: redirect("https://u:" + secret + "@[::1/?t=" + secret)},
		{name: "redirect to another protocol", serve: redirect("ftp://u:" + secret + "@example.com/")},
		{name: "redirect to nobody", serve: redirect("https://u:" + secret + "@127.0.0.1:1/" + secret)},
		{name: "unknown certificate", with: func(_ *testing.T, setup *setup, _ *url.URL) { setup.sys.web = newWebClient() }},
		{name: "nobody there", with: func(_ *testing.T, _ *setup, address *url.URL) { address.Host = "127.0.0.1:1" }},
		{name: "another protocol", with: func(_ *testing.T, _ *setup, address *url.URL) { address.Scheme = "ftp" }},
		{name: "a proxy that is no address", with: func(_ *testing.T, setup *setup, _ *url.URL) {
			setup.sys.web.Transport.(*http.Transport).Proxy = func(*http.Request) (*url.URL, error) {
				return nil, fmt.Errorf("invalid proxy address %q", "http://u:"+secret+"@[::1")
			}
		}},
		{name: "a proxy that is gone", with: func(_ *testing.T, setup *setup, _ *url.URL) {
			setup.sys.web.Transport.(*http.Transport).Proxy = http.ProxyURL(&url.URL{
				Scheme: "http", Host: "127.0.0.1:1", User: url.UserPassword("u", secret)})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newSetup(t)
			setup.web.handle("/debian", tc.serve)
			src := setup.web.source("/debian", []byte("image"))
			address, err := url.Parse(src.URL)
			must.NoError(t, err)
			address.User = url.UserPassword("u", secret)
			address.RawQuery = "token=" + secret
			if tc.with != nil {
				tc.with(t, setup, address)
			}
			src.URL = address.String()
			s := setup.open(t)
			r := request("vm", src, GiB)
			r.Progress = func(text string) {
				if strings.Contains(text, secret) {
					t.Error("in a text for the user:", text)
				}
			}
			err = s.Image(t.Context(), r)
			if tc.name == "it works" {
				must.NoError(t, err)
				_, err = s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
				must.NoError(t, err)
			} else {
				must.Error(t, err)
				t.Log(err)
				for e := err; e != nil; e = errors.Unwrap(e) {
					must.StrNotContains(t, e.Error(), secret)
				}
				must.StrNotContains(t, fmt.Sprintf("%+v %#v", err, err), secret)
			}
			must.StrNotContains(t, setup.log.String(), secret)
			must.NoError(t, filepath.WalkDir(setup.dir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || !d.Type().IsRegular() || d.Name() == markerName {
					return err
				}
				text, err := os.ReadFile(path)
				must.StrNotContains(t, path+string(text), secret)
				return err
			}))
		})
	}
}

// A text that cannot be read is no address, and its error would show it.
func TestImage_AddressThatIsNone(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.source("/debian", nil)
	src.URL = "https://u:5ecret@[::1"
	err := s.Image(t.Context(), request("vm", src, GiB))
	must.ErrorContains(t, err, "not an address")
	must.StrNotContains(t, err.Error(), "5ecret")
}

// Real servers speak HTTP/2, and its errors are others.
func TestDownload_HTTP2(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.web.Close()
	setup.web.Server = httptest.NewUnstartedServer(setup.web)
	setup.web.Config.ErrorLog = hclog.NewNullLogger().StandardLogger(nil)
	setup.web.EnableHTTP2 = true
	setup.web.StartTLS()
	t.Cleanup(setup.web.Close)
	setup.sys.web = setup.web.client()
	s := setup.open(t)

	image := content("debian", 3*MiB)
	var proto atomic.Value
	setup.web.handle("/debian", func(rw http.ResponseWriter, r *http.Request) {
		proto.Store(r.Proto)
		_, _ = rw.Write(image)
	})
	must.NoError(t, s.Image(t.Context(), request("vm", setup.web.source("/debian", image), GiB)))
	must.Eq(t, "HTTP/2.0", proto.Load().(string))

	open := make(chan struct{})
	close(open)
	setup.web.handle("/half", halfAnswer(open))
	src := setup.web.source("/half", nil)
	src.URL += "?token=5ecret"
	err := s.Image(t.Context(), request("vm", src, GiB))
	must.ErrorContains(t, err, "company/half")
	must.StrNotContains(t, err.Error(), "5ecret")
	nothingLeft(t, s)
}

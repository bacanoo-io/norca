// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// frameStreams are the methods that return a stream of frames.
var frameStreams = map[string]func(c *Client, stop <-chan struct{}, q *QueryOptions) (<-chan *StreamFrame, <-chan error){
	"Stream": func(c *Client, stop <-chan struct{}, q *QueryOptions) (<-chan *StreamFrame, <-chan error) {
		return c.AllocFS().Stream(&Allocation{ID: "a", NodeID: "n"}, "x", OriginStart, 0, stop, q)
	},
	"Logs": func(c *Client, stop <-chan struct{}, q *QueryOptions) (<-chan *StreamFrame, <-chan error) {
		return c.AllocFS().Logs(&Allocation{ID: "a", NodeID: "n"}, true, "web", FSLogNameStdout, OriginStart, 0, stop, q)
	},
	"Monitor": func(c *Client, stop <-chan struct{}, q *QueryOptions) (<-chan *StreamFrame, <-chan error) {
		return c.Agent().Monitor(stop, q)
	},
}

// frameServer answers the requests of the frameStreams with write, and all
// others with an error.
func frameServer(t *testing.T, write func(w http.ResponseWriter, r *http.Request)) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/client/fs/") && r.URL.Path != "/v1/agent/monitor" {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		write(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(&Config{Address: srv.URL, Region: "global"})
	must.NoError(t, err)
	return c
}

const testFrame = `{"Data":"aGVsbG8=","File":"x"}` // hello

// A stream ends when the caller stops it or ends the context, also when nobody
// reads the frames any more and while no frame comes. The channel of the frames
// is closed then, and nothing is left behind.
func TestFrameStream_Stop(t *testing.T) {
	// Not parallel: it counts goroutines.

	for name, start := range frameStreams {
		for _, endless := range []bool{true, false} {
			for _, byContext := range []bool{true, false} {
				t.Run(name+map[bool]string{true: " full", false: " silent"}[endless]+
					map[bool]string{true: " context", false: " channel"}[byContext], func(t *testing.T) {
					c := frameServer(t, func(w http.ResponseWriter, r *http.Request) {
						for r.Context().Err() == nil {
							if _, err := io.WriteString(w, testFrame); err != nil {
								return
							}
							w.(http.Flusher).Flush()
							if !endless {
								<-r.Context().Done()
							}
							time.Sleep(time.Millisecond)
						}
					})
					before := apiGoroutines()
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					stop := make(chan struct{})
					frames, errCh := start(c, stop, (&QueryOptions{}).WithContext(ctx))
					<-frames
					if endless {
						for len(frames) < cap(frames) {
							time.Sleep(time.Millisecond)
						}
					}

					if byContext {
						cancel()
					} else {
						close(stop)
					}
					for deadline := time.Now().Add(5 * time.Second); apiGoroutines() > before; time.Sleep(5 * time.Millisecond) {
						must.True(t, time.Now().Before(deadline), must.Sprint("a goroutine of the stream is still there"))
					}
					for {
						select {
						case _, ok := <-frames:
							if ok {
								continue
							}
						default:
							t.Fatal("the channel of the frames is open")
						}
						break
					}
					select {
					case err := <-errCh:
						must.True(t, byContext, must.Sprint("the caller stopped the stream: ", err))
						must.ErrorIs(t, err, context.Canceled)
					default:
						must.False(t, byContext, must.Sprint("the error of the context is missing"))
					}
				})
			}
		}
	}
}

// apiGoroutines returns the number of goroutines that this package started.
func apiGoroutines() int {
	buf := make([]byte, 4<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if _, by, ok := strings.Cut(g, "created by github.com/bacanoo-io/norca/norca/api."); ok && !strings.HasPrefix(by, "Test") {
			n++
		}
	}
	return n
}

// The reader gets all of a stream that ends while frames wait for it.
func TestFrameStream_ReadToEnd(t *testing.T) {
	testutil.Parallel(t)

	c := frameServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat(testFrame, 8))
	})
	for name, start := range frameStreams {
		for range 20 {
			stop := make(chan struct{})
			frames, errCh := start(c, stop, nil)
			for len(frames) < 8 {
				time.Sleep(time.Millisecond)
			}
			r := NewFrameReader(frames, errCh, stop)
			data, err := io.ReadAll(r)
			must.NoError(t, err)
			must.Eq(t, strings.Repeat("hello", 8), string(data), must.Sprint(name))
			must.NoError(t, r.Close())
		}
	}
}

// A stream that breaks is not one that ends.
func TestFrameStream_Broken(t *testing.T) {
	testutil.Parallel(t)

	c := frameServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, testFrame+`the node is gone`)
	})
	for name, start := range frameStreams {
		stop := make(chan struct{})
		frames, errCh := start(c, stop, nil)
		data, err := io.ReadAll(NewFrameReader(frames, errCh, stop))
		must.Error(t, err, must.Sprint(name))
		must.Eq(t, "hello", string(data))
		if name == "Logs" {
			must.ErrorContains(t, err, "the node is gone")
		}
	}
}

func TestFrameReader_Error(t *testing.T) {
	testutil.Parallel(t)

	for _, closed := range []bool{true, false} {
		// The choice of a select is random.
		for range 50 {
			frames, errCh := make(chan *StreamFrame, 10), make(chan error, 1)
			for range 8 {
				frames <- &StreamFrame{Data: []byte("hello")}
			}
			broken := errors.New("broken")
			errCh <- broken
			if closed {
				close(frames)
			}
			r := NewFrameReader(frames, errCh, make(chan struct{}))
			data, err := io.ReadAll(r)
			must.ErrorIs(t, err, broken)
			must.Eq(t, strings.Repeat("hello", 8), string(data))

			// It stays the end.
			_, err = r.Read(make([]byte, 1))
			must.ErrorIs(t, err, broken)
		}
	}
}

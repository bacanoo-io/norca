// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package framer

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/kr/pretty"
)

// This test checks, that even if the frame size has not been hit, a flush will
// periodically occur.
func TestStreamFramer_Flush(t *testing.T) {
	// Create the stream framer
	frames := make(chan *StreamFrame, 10)
	hRate, bWindow := 100*time.Millisecond, 100*time.Millisecond
	sf := NewStreamFramer(t.Context(), frames, hRate, bWindow, 100)
	sf.Run()

	f := "foo"
	fe := "bar"
	d := []byte{0xa}
	o := int64(10)

	// Start the reader
	resultCh := make(chan struct{})
	go func() {
		for {
			frame := <-frames

			if frame.IsHeartbeat() {
				continue
			}

			if reflect.DeepEqual(frame.Data, d) && frame.Offset == o && frame.File == f && frame.FileEvent == fe {
				resultCh <- struct{}{}
				return
			}

		}
	}()

	// Write only 1 byte so we do not hit the frame size
	if err := sf.Send(f, fe, d, o); err != nil {
		t.Fatalf("Send() failed %v", err)
	}

	select {
	case <-resultCh:
	case <-time.After(10 * time.Duration(testutil.TestMultiplier()) * bWindow):
		t.Fatalf("failed to flush")
	}

	// Shutdown
	sf.Destroy()

	select {
	case <-sf.ExitCh():
	case <-time.After(10 * time.Duration(testutil.TestMultiplier()) * hRate):
		t.Fatalf("exit channel should close")
	}

	if _, ok := <-frames; ok {
		t.Fatal("out channel should be closed")
	}
}

// This test checks that frames will be batched till the frame size is hit (in
// the case that is before the flush).
func TestStreamFramer_Batch(t *testing.T) {
	// Ensure the batch window doesn't get hit
	hRate, bWindow := 100*time.Millisecond, 500*time.Millisecond

	// Create the stream framer
	frames := make(chan *StreamFrame, 10)
	sf := NewStreamFramer(t.Context(), frames, hRate, bWindow, 3)
	sf.Run()

	f := "foo"
	fe := "bar"
	d := []byte{0xa, 0xb, 0xc}
	o := int64(10)

	// Start the reader
	resultCh := make(chan struct{})
	go func() {
		for {
			frame := <-frames
			if frame.IsHeartbeat() {
				continue
			}

			if reflect.DeepEqual(frame.Data, d) && frame.Offset == o && frame.File == f && frame.FileEvent == fe {
				resultCh <- struct{}{}
				return
			}
		}
	}()

	// Write only 1 byte so we do not hit the frame size
	if err := sf.Send(f, fe, d[:1], o); err != nil {
		t.Fatalf("Send() failed %v", err)
	}

	// Ensure we didn't get any data
	select {
	case <-resultCh:
		t.Fatalf("Got data before frame size reached")
	case <-time.After(bWindow / 2):
	}

	// Write the rest so we hit the frame size
	if err := sf.Send(f, fe, d[1:], o); err != nil {
		t.Fatalf("Send() failed %v", err)
	}

	// Ensure we get data
	select {
	case <-resultCh:
	case <-time.After(10 * time.Duration(testutil.TestMultiplier()) * bWindow):
		t.Fatalf("Did not receive data after batch size reached")
	}

	// Shutdown
	sf.Destroy()

	select {
	case <-sf.ExitCh():
	case <-time.After(10 * time.Duration(testutil.TestMultiplier()) * hRate):
		t.Fatalf("exit channel should close")
	}

	if f, ok := <-frames; ok {
		t.Fatalf("out channel should be closed. recv: %s", pretty.Sprint(f))
	}
}

func TestStreamFramer_Heartbeat(t *testing.T) {
	// Create the stream framer
	frames := make(chan *StreamFrame, 10)
	hRate, bWindow := 100*time.Millisecond, 100*time.Millisecond
	sf := NewStreamFramer(t.Context(), frames, hRate, bWindow, 100)
	sf.Run()

	// Start the reader
	resultCh := make(chan struct{})
	go func() {
		for {
			frame := <-frames
			if frame.IsHeartbeat() {
				resultCh <- struct{}{}
				return
			}
		}
	}()

	select {
	case <-resultCh:
	case <-time.After(10 * time.Duration(testutil.TestMultiplier()) * hRate):
		t.Fatalf("failed to heartbeat")
	}

	// Shutdown
	sf.Destroy()

	select {
	case <-sf.ExitCh():
	case <-time.After(10 * time.Duration(testutil.TestMultiplier()) * hRate):
		t.Fatalf("exit channel should close")
	}

	if _, ok := <-frames; ok {
		t.Fatal("out channel should be closed")
	}
}

// This test checks that frames are received in order
func TestStreamFramer_Order(t *testing.T) {
	// Ensure the batch window doesn't get hit
	hRate, bWindow := 100*time.Millisecond, 10*time.Millisecond
	// Create the stream framer
	frames := make(chan *StreamFrame, 10)
	sf := NewStreamFramer(t.Context(), frames, hRate, bWindow, 10)
	sf.Run()

	files := []string{"1", "2", "3", "4", "5"}
	input := bytes.NewBuffer(make([]byte, 0, 100000))
	for i := 0; i <= 1000; i++ {
		str := strconv.Itoa(i) + ","
		input.WriteString(str)
	}

	expected := bytes.NewBuffer(make([]byte, 0, 100000))
	for range files {
		expected.Write(input.Bytes())
	}
	receivedBuf := bytes.NewBuffer(make([]byte, 0, 100000))

	// Start the reader
	resultCh := make(chan struct{})
	go func() {
		for {
			frame := <-frames
			if frame.IsHeartbeat() {
				continue
			}

			receivedBuf.Write(frame.Data)

			if reflect.DeepEqual(expected, receivedBuf) {
				resultCh <- struct{}{}
				return
			}
		}
	}()

	// Send the data
	b := input.Bytes()
	shards := 10
	each := len(b) / shards
	for _, f := range files {
		for i := 0; i < shards; i++ {
			l, r := each*i, each*(i+1)
			if i == shards-1 {
				r = len(b)
			}

			if err := sf.Send(f, "", b[l:r], 0); err != nil {
				t.Fatalf("Send() failed %v", err)
			}
		}
	}

	// Ensure we get data
	select {
	case <-resultCh:
	case <-time.After(10 * time.Duration(testutil.TestMultiplier()) * bWindow):
		if reflect.DeepEqual(expected, receivedBuf) {
			got := receivedBuf.String()
			want := expected.String()
			t.Fatalf("Got %v; want %v", got, want)
		}
	}

	// Shutdown
	sf.Destroy()

	select {
	case <-sf.ExitCh():
	case <-time.After(10 * time.Duration(testutil.TestMultiplier()) * hRate):
		t.Fatalf("exit channel should close")
	}

	if _, ok := <-frames; ok {
		t.Fatal("out channel should be closed")
	}
}

// requireReturns fails the test if f does not come back.
func requireReturns(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(time.Duration(testutil.TestMultiplier()) * 3 * time.Second):
		t.Fatalf("%s still blocks", what)
	}
}

// A reader that leaves while the framer waits for room must block neither the
// producer in Send nor Destroy.
func TestStreamFramer_ReaderGone_BlockedSend(t *testing.T) {
	ctx, readerLeaves := context.WithCancel(t.Context())
	defer readerLeaves()

	frames := make(chan *StreamFrame, 4)
	sf := NewStreamFramer(ctx, frames, time.Hour, time.Hour, 1024)
	sf.Run()

	sendErr := make(chan error, 1)
	go func() {
		for {
			if err := sf.Send("foo", "", make([]byte, 1024), 0); err != nil {
				sendErr <- err
				return
			}
		}
	}()

	// The buffer is full, so the producer waits in Send or is about to
	for len(frames) < cap(frames) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	readerLeaves()

	requireReturns(t, "Destroy", sf.Destroy)
	requireReturns(t, "Send", func() {
		if err := <-sendErr; err == nil {
			t.Error("Send should say that nobody reads")
		}
	})
}

// The producer learns that the reader has left without anybody calling
// Destroy, since the producer is often the one that calls it.
func TestStreamFramer_ReaderGone_SendFails(t *testing.T) {
	ctx, readerLeaves := context.WithCancel(t.Context())
	sf := NewStreamFramer(ctx, make(chan *StreamFrame), time.Hour, time.Hour, 4)
	sf.Run()
	defer sf.Destroy()
	readerLeaves()

	requireReturns(t, "Send", func() {
		if err := sf.Send("foo", "", []byte("12345678"), 0); err == nil {
			t.Error("Send should say that nobody reads")
		}
	})
	requireReturns(t, "the run routine", func() { <-sf.ExitCh() })
}

// Destroy flushes the last frame, but not to a reader that has left.
func TestStreamFramer_ReaderGone_PendingFrame(t *testing.T) {
	ctx, readerLeaves := context.WithCancel(t.Context())
	sf := NewStreamFramer(ctx, make(chan *StreamFrame), time.Hour, time.Hour, 1024)
	sf.Run()
	if err := sf.Send("foo", "", []byte("x"), 0); err != nil {
		t.Fatalf("Send() failed %v", err)
	}
	readerLeaves()
	requireReturns(t, "Destroy", sf.Destroy)
}

// A heartbeat or a flush that waits for a reader ends when the reader leaves.
func TestStreamFramer_ReaderGone_BlockedTickers(t *testing.T) {
	ctx, readerLeaves := context.WithCancel(t.Context())
	sf := NewStreamFramer(ctx, make(chan *StreamFrame), 5*time.Millisecond, 5*time.Millisecond, 1024)
	sf.Run()
	if err := sf.Send("foo", "", []byte("x"), 0); err != nil {
		t.Fatalf("Send() failed %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	readerLeaves()
	requireReturns(t, "Destroy", sf.Destroy)
}

// A slow reader that stays gets every byte, the last short frame included,
// and then the end of the channel.
func TestStreamFramer_ReaderStays_GetsEverything(t *testing.T) {
	want := bytes.Repeat([]byte("0123456789"), 1000)
	frames := make(chan *StreamFrame)
	sf := NewStreamFramer(t.Context(), frames, time.Hour, time.Hour, 64)
	sf.Run()

	sendErr := make(chan error, 1)
	go func() {
		defer sf.Destroy()
		for chunk := range slices.Chunk(want, 77) {
			if err := sf.Send("foo", "", chunk, 0); err != nil {
				sendErr <- err
				return
			}
		}
		sendErr <- nil
	}()

	var got []byte
	requireReturns(t, "the reader", func() {
		for frame := range frames {
			got = append(got, frame.Data...)
			if len(got)%1024 < 64 {
				time.Sleep(time.Millisecond)
			}
		}
	})
	if err := <-sendErr; err != nil {
		t.Fatalf("Send() failed %v", err)
	}
	if !bytes.Equal(want, got) {
		t.Fatalf("received %d bytes, want %d", len(got), len(want))
	}
}

// The frame of a file event is sent once: nothing of it is left for the flusher
// or for Destroy.
func TestStreamFramer_EventOnce(t *testing.T) {
	const frameSize = 4
	for _, tc := range []struct {
		name string
		data string
		want []string
	}{
		{name: "without data", want: []string{""}},
		{name: "a full frame", data: "abcd", want: []string{"abcd"}},
		{name: "more than a frame", data: "abcdef", want: []string{"abcd", "ef"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := make(chan *StreamFrame, 32)
			sf := NewStreamFramer(t.Context(), frames, time.Hour, 10*time.Millisecond, frameSize)
			sf.Run()
			if err := sf.Send("f", "file deleted", []byte(tc.data), 7); err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond)
			sf.Destroy()

			var got []string
			offset := int64(7)
			for f := range frames {
				if f.FileEvent != "file deleted" || f.File != "f" || f.Offset != offset {
					t.Errorf("frame %+v, want the event at offset %d", f, offset)
				}
				offset += int64(len(f.Data))
				got = append(got, string(f.Data))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("frames with %q, want %q", got, tc.want)
			}
		})
	}
}

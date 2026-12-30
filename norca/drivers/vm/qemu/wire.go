// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	// headerSize is the length of a packet without its content: the length
	// itself and six numbers.
	headerSize = 28
	// maxPacket is more than the daemon sends (32 MiB).
	maxPacket = 64 << 20

	procConnectOpen = 1
	packetReply     = 1
)

// wire is the socket between the library and the daemon. It hands on what the
// daemon sends, one packet after the other, and guards against two faults of the
// library, which the library cannot be asked to avoid:
//
//   - It makes a buffer of the length that a packet names. A length below that
//     of the header is a panic in a goroutine of the library, which ends the
//     whole agent.
//   - Its Connect stores the channel of Disconnected after the last answer,
//     without a lock. If the connection ends just before, two goroutines use this
//     field at once, and the channel is never closed. So the end of the connection
//     is not shown to the library before Connect has returned.
type wire struct {
	net.Conn
	ready  chan struct{} // closed when Connect has returned
	closed chan struct{} // closed when the socket was closed on this side
	once   sync.Once

	// Only the one goroutine of the library that reads uses these.
	head   []byte // of the present packet, not handed on yet
	left   int    // of its content, not read yet
	opened bool   // the last answer of the opening was handed on
}

func newWire(c net.Conn) *wire {
	return &wire{Conn: c, ready: make(chan struct{}), closed: make(chan struct{})}
}

func (w *wire) Close() error {
	w.once.Do(func() { close(w.closed) })
	return w.Conn.Close()
}

func (w *wire) Read(b []byte) (int, error) {
	n, err := w.read(b)
	if err != nil {
		// The library ends to read now and leaves the socket open.
		w.Close()
	}
	return n, err
}

func (w *wire) read(b []byte) (int, error) {
	if len(w.head) == 0 && w.left == 0 {
		// The library asks for a packet when it is done with the one before.
		if w.opened {
			w.awaitConnect()
		}
		if err := w.next(); err != nil {
			return 0, err
		}
	}
	if len(w.head) > 0 {
		n := copy(b, w.head)
		w.head = w.head[n:]
		return n, nil
	}
	n, err := w.Conn.Read(b[:min(len(b), w.left)])
	w.left -= n
	return n, err
}

// awaitConnect waits until Connect has returned. Usually this takes no time. But
// if the answer to the opening had a wrong number, Connect waits for another one
// until the library reads the end of the socket, so this may not wait for ever.
func (w *wire) awaitConnect() {
	select {
	case <-w.ready:
		return
	case <-w.closed:
	}
	select {
	case <-w.ready:
	case <-time.After(stuckAfter / 2):
	}
}

// next reads the header of a packet.
func (w *wire) next() error {
	head := make([]byte, headerSize)
	if _, err := io.ReadFull(w.Conn, head); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(head)
	if size < headerSize || size > maxPacket {
		return fmt.Errorf("libvirt sent a packet with the length %d", size)
	}
	w.head, w.left = head, int(size)-headerSize

	proc, kind, status := binary.BigEndian.Uint32(head[12:]), binary.BigEndian.Uint32(head[16:]), binary.BigEndian.Uint32(head[24:])
	if proc == procConnectOpen && kind == packetReply && status == 0 {
		w.opened = true
	}
	return nil
}

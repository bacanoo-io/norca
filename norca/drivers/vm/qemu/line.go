// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"slices"
	"sync"
)

// maxInRow is how many shutdowns get a place one after the other while another
// call waits for one too. So the others do not wait for ever.
const maxInRow = 4

// line gives out a fixed number of places, in the order in which the calls came.
// Those that join by front go before the others.
type line struct {
	mu    sync.Mutex
	free  int
	first []chan struct{}
	rest  []chan struct{}
	inRow int // how many of first got a place while one of rest waited
}

// front is a line for the calls that go first.
type front struct{ *line }

// place is a line or its front.
type place interface {
	// join returns a channel that gets one value when the caller has its place.
	join() chan struct{}
	// leave gives the place back, or ends the waiting for it.
	leave(chan struct{})
}

func newLine(places int) *line { return &line{free: places} }

func (l *line) join() chan struct{} { return l.add(&l.rest) }

func (f front) join() chan struct{} { return f.add(&f.first) }

func (l *line) add(queue *[]chan struct{}) chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	mine := make(chan struct{}, 1)
	if l.free > 0 { // then nobody waits
		l.free--
		mine <- struct{}{}
	} else {
		*queue = append(*queue, mine)
	}
	return mine
}

func (l *line) leave(mine chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, queue := range []*[]chan struct{}{&l.first, &l.rest} {
		if i := slices.Index(*queue, mine); i >= 0 {
			*queue = slices.Delete(*queue, i, i+1)
			return
		}
	}

	// It had a place, also if it did not look any more.
	next := &l.first
	if len(l.rest) > 0 {
		if len(l.first) == 0 || l.inRow == maxInRow {
			next, l.inRow = &l.rest, 0
		} else {
			l.inRow++
		}
	}
	if len(*next) == 0 {
		l.free++
		return
	}
	(*next)[0] <- struct{}{}
	*next = slices.Delete(*next, 0, 1)
}

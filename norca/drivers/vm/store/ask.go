// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// awayError says that a pool cannot be used now, and that this can end.
type awayError struct {
	text   string
	silent bool // the file system does not answer
}

func (e *awayError) Error() string        { return e.text }
func (e *awayError) Is(target error) bool { return target == ErrPoolAway }

func isSilent(err error) bool {
	e, ok := errors.AsType[*awayError](err)
	return ok && e.silent
}

// job is a look at the files of a pool, or a short change of them.
type job struct {
	done chan struct{} // closed when the file system answered
	late chan struct{} // closed when it takes too long

	// These need pool.mu.
	isLate bool
	seen   time.Time // the last sign of life
	watch  *time.Timer
}

// ask does something with the files of a pool, and returns what do returns.
//
// If the disk or the server of a file system is gone, the kernel holds all who look
// at it, and nothing can end them. So do runs in a goroutine of its own, and a pool
// has one of them at a time. Without an answer for some seconds the pool is silent:
// this call and all further ones get an error, until do comes back.
//
// After such an error, or after the end of ctx, do can still go on and do its work
// later. Who needs to know waits for it with settle.
func ask[T any](ctx context.Context, p *pool, do func() (T, error)) (T, error) {
	var none T
	j, err := p.begin(ctx)
	if err != nil {
		return none, err
	}
	type answer struct {
		value T
		err   error
	}
	answers := make(chan answer, 1)
	go func() {
		value, err := do()
		p.end(j)
		answers <- answer{value, err}
	}()
	select {
	case a := <-answers:
		return a.value, a.err
	case <-j.late:
		return none, p.silent()
	case <-ctx.Done():
		return none, context.Cause(ctx)
	}
}

// begin waits for its turn.
func (p *pool) begin(ctx context.Context) (*job, error) {
	for {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, errClosed
		}
		before := p.job
		if before == nil {
			j := &job{done: make(chan struct{}), late: make(chan struct{}), seen: time.Now()}
			j.watch = time.AfterFunc(p.sys.answer, func() { p.look(j) })
			p.job = j
			p.running++
			p.mu.Unlock()
			return j, nil
		}
		isLate := before.isLate
		p.mu.Unlock()
		if isLate {
			return nil, p.silent()
		}
		select {
		case <-before.done:
		case <-before.late:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

func (p *pool) end(j *job) {
	p.mu.Lock()
	defer p.mu.Unlock()
	j.watch.Stop()
	p.job = nil
	if j.isLate {
		p.log.Info("the file system of a pool answers again", "pool", p.name, "path", p.config.Path)
	}
	close(j.done)
	p.leave()
}

// look says that the pool is silent if the job gave no sign of life for too long.
func (p *pool) look(j *job) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.job != j || j.isLate {
		return
	}
	if rest := p.sys.answer - time.Since(j.seen); rest > 0 {
		j.watch.Reset(rest)
		return
	}
	j.isLate = true
	close(j.late)
	p.log.Warn("the file system of a pool does not answer, and the pool cannot be used until it does",
		"pool", p.name, "path", p.config.Path)
}

// alive is for a job that looks at many files: each of them has the time that the
// file system may take.
func (p *pool) alive() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.job != nil {
		p.job.seen = time.Now()
	}
}

// settle waits until no job runs, however long that takes.
func (p *pool) settle() {
	p.mu.Lock()
	j := p.job
	p.mu.Unlock()
	if j != nil {
		<-j.done
	}
}

func (p *pool) silent() error {
	return &awayError{fmt.Sprintf("the pool %q does not answer: a look at %s takes more than %s", p.name, p.config.Path, p.sys.answer), true}
}

// await waits for work that somebody else does in a pool: until it is done, until
// ctx ends, or until the pool is silent.
func (s *Store) await(ctx context.Context, p *pool, done <-chan struct{}) error {
	tick := time.NewTicker(s.sys.answer)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-s.ctx.Done():
			return errClosed
		case <-tick.C:
			if err := p.touch(ctx); err != nil {
				return err
			}
		}
	}
}

// touch asks for any answer, and returns an error only if there is none.
func (p *pool) touch(ctx context.Context) error {
	_, err := ask(ctx, p, func() (struct{}, error) {
		_, _ = p.find()
		return struct{}{}, nil
	})
	return err
}

// goOn runs work in the background, and the pools stay open for it. The caller has
// s.mu and knows that the store is open, or it is such work itself.
func (s *Store) goOn(work func(), pools ...*pool) {
	for _, p := range pools {
		p.enter()
	}
	go func() {
		defer func() {
			for _, p := range pools {
				p.mu.Lock()
				p.leave()
				p.mu.Unlock()
			}
		}()
		work()
	}()
}

func (p *pool) enter() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running++
}

// leave needs p.mu.
func (p *pool) leave() {
	p.running--
	if p.running == 0 {
		p.idle.Broadcast()
	}
}

// shut gives the pool free when nothing runs in it any more. The result comes then.
func (p *pool) shut() <-chan error {
	result := make(chan error, 1)
	go func() {
		p.mu.Lock()
		for p.running > 0 {
			p.idle.Wait()
		}
		p.closed = true
		var lock *os.File
		if p.opened != nil {
			lock, p.opened.lock = p.opened.lock, nil
		}
		p.mu.Unlock()
		if lock == nil {
			result <- nil
			return
		}
		result <- lock.Close() // this ends the lock
	}()
	return result
}

// turn does something with the files of a pool that is there, and then reads what the
// pool has. So the store knows of a pool what its last turn left, also if nobody waits
// for that turn any more, and nobody has to look at a pool for a question about another
// one. If do has no error, then changes what is counted, at the same moment. It has s.mu.
func (s *Store) turn(ctx context.Context, p *pool, do func() error, then func()) error {
	_, err := ask(ctx, p, func() (struct{}, error) {
		if err := p.ready(); err != nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			p.unread = err
			return struct{}{}, err
		}
		err := do()
		files, unread := s.read(p)

		s.mu.Lock()
		defer s.mu.Unlock()
		p.unread = unread
		if unread == nil {
			p.files = files
		}
		if err == nil {
			then()
		}
		return struct{}{}, err
	})
	return err
}

// refresh reads what a pool has now.
func (s *Store) refresh(ctx context.Context, p *pool) error {
	var unread error
	err := s.turn(ctx, p, func() error { return nil }, func() { unread = p.unread })
	if err != nil {
		return err
	}
	return unread
}

// away says why nobody knows what a pool has now. It needs s.mu.
func (s *Store) away(p *pool) error {
	p.mu.Lock()
	isSilent := p.job != nil && p.job.isLate
	p.mu.Unlock()
	switch {
	case isSilent:
		return p.silent()
	case p.unread != nil:
		return p.unread
	case p.files == nil:
		return &awayError{text: fmt.Sprintf("the pool %q was not there yet", p.name)}
	}
	return nil
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	hclog "github.com/hashicorp/go-hclog"
)

const (
	vmImageHookName = "vm_image"

	// imageProgressInterval is the least time between two events of one load. Each
	// event goes to the servers.
	imageProgressInterval = 5 * time.Second

	// imageEndTimeout is how long a driver can take to end a load before the log says it
	imageEndTimeout = 10 * time.Second

	// askRetryBase and askRetryLimit are the first and the longest time between two
	// questions for an image
	askRetryBase, askRetryLimit = time.Second, 30 * time.Second

	// askAgainAfter is how old an answer of the servers can be at the start of the VM. An
	// image that is on the host is ready well before.
	askAgainAfter = time.Second

	// prepareAgainAfter is how long the servers can take for their second answer before the
	// image is prepared again. A driver keeps it for 10 minutes (drivers.ImagePreparer).
	prepareAgainAfter = 5 * time.Minute
)

var _ interfaces.TaskPrestartHook = (*vmImageHook)(nil)

// vmImageHook has the driver load the image of the task before each start. It asks the
// servers first, also if the host has the image, because an administrator can block it, and
// again after a load, which can take long. Only a task whose driver is a
// drivers.ImagePreparer has it.
type vmImageHook struct {
	driver     drivers.ImagePreparer
	rpc        config.RPCer
	region     string
	nodeSecret string
	running    func() bool

	// event emits an event that takes the place of old (TaskRunner.replaceEvent).
	event  func(old, event *structs.TaskEvent)
	logger hclog.Logger
}

func (*vmImageHook) Name() string { return vmImageHookName }

// Prestart is never done: the image can be gone from the host at the next start.
func (h *vmImageHook) Prestart(ctx context.Context, req *interfaces.TaskPrestartRequest, _ *interfaces.TaskPrestartResponse) error {
	if h.running() {
		return nil // the client attaches to the task, which is no start
	}

	source, err := h.ask(ctx, req.Alloc, req.Task.Name)
	for {
		// If ctx ends, the task is killed or the client shuts down. The task runner looks at
		// that after the hooks and does not start the task. An error would count as a failed
		// start.
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			return refusedStart(err)
		}

		begin := time.Now()
		err = h.prepare(ctx, req, source)
		duration := time.Since(begin)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			return err
		}
		h.logger.Debug("the image is on the host", "duration", duration)
		if duration <= askAgainAfter {
			return nil
		}

		// There is a next round only if the load and this answer both took long.
		begin = time.Now()
		source, err = h.ask(ctx, req.Alloc, req.Task.Name)
		if err == nil && time.Since(begin) <= prepareAgainAfter {
			return nil
		}
	}
}

// prepare has the driver prepare the image, and makes events of its progress.
func (h *vmImageHook) prepare(ctx context.Context, req *interfaces.TaskPrestartRequest,
	source func(context.Context) (*structs.VMImageSource, error)) error {
	hidden := &addressFilter{}
	if image, err := source(ctx); err == nil {
		hidden.add(image.URL)
	}
	progress := &imageProgress{event: h.event}
	returned := make(chan struct{})
	go h.warnOfLongEnd(ctx, returned, req.Task)
	err := h.driver.PrepareImage(ctx, &drivers.ImageRequest{
		AllocID:  req.Alloc.ID,
		Task:     req.Task.Name,
		Config:   req.Task.Config,
		Source:   source,
		Progress: func(text string) { progress.report(hidden.clean(text)) },
	})
	close(returned)
	progress.close()

	if err != nil {
		return imageError(fmt.Errorf("failed to load the image: %w", err), hidden)
	}
	return nil
}

// refusedStart returns the error of a start that the servers refuse for good.
func refusedStart(err error) error {
	return imageError(fmt.Errorf("the servers refuse the start: %w", structs.NewRecoverableError(err, false)), &addressFilter{})
}

// warnOfLongEnd writes a warning if the driver has not returned some time after the end of
// ctx. The kill of the task, a drain and the end of the client wait for it, without a limit.
// The logger has the names of the allocation and the task.
func (h *vmImageHook) warnOfLongEnd(ctx context.Context, returned <-chan struct{}, task *structs.Task) {
	select {
	case <-ctx.Done():
	case <-returned:
		return
	}
	select {
	case <-time.After(imageEndTimeout):
		h.logger.Warn("the task was killed or the client ends, and both wait: the driver has not ended the load of the image",
			"driver", task.Driver, "waited", imageEndTimeout)
	case <-returned:
	}
}

// ask asks the servers for the source of the image until they give a final answer. source
// is that answer for the driver. err is set if the task must not start, also if its image is
// on the host.
//
// Only what is known to be final ends the wait. Everything else can pass: there is no leader,
// a new one is not ready yet, or no server can be reached. The restart policy counts no
// attempt for it: the VM has done nothing wrong. ctx ends the wait.
func (h *vmImageHook) ask(ctx context.Context, alloc *structs.Allocation, task string) (source func(context.Context) (*structs.VMImageSource, error), err error) {
	for attempt := uint64(0); ; attempt++ {
		image, err := h.askOnce(ctx, alloc, task)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		code, msg, coded := structs.CodeFromRPCCodedErr(err)
		switch {
		case err == nil:
			return func(context.Context) (*structs.VMImageSource, error) { return image, nil }, nil
		case structs.IsErrPermissionDenied(err), coded && code == structs.VMImageBlockedCode:
			if coded {
				err = errors.New(msg)
			}
			return nil, err
		case coded && (code == http.StatusNotFound || code == structs.VMImageNoSourceCode):
			// The source does not give this image any more. That does not matter if the
			// host has it.
			gone := structs.NewRecoverableError(errors.New(msg), false)
			return func(context.Context) (*structs.VMImageSource, error) { return nil, gone }, nil
		}

		if coded {
			err = errors.New(msg)
		}
		if attempt == 0 {
			cause := (&addressFilter{}).clean(err.Error())
			h.event(nil, structs.NewTaskEvent(structs.TaskDriverMessage).
				SetDriverMessage("the start waits until the servers answer for the image: "+cause))
			h.logger.Warn("the start waits until the servers answer for the image", "error", cause)
		}
		wait := helper.Backoff(askRetryBase, askRetryLimit, attempt)
		timer := time.NewTimer(wait/2 + helper.RandomStagger(wait/2)) // many nodes ask a new leader
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// askOnce asks the servers for the source of the image. The RPC cannot be cancelled, so it
// runs on a goroutine of its own, which ends with it.
func (h *vmImageHook) askOnce(ctx context.Context, alloc *structs.Allocation, task string) (*structs.VMImageSource, error) {
	type result struct {
		image *structs.VMImageSource
		err   error
	}
	done := make(chan result, 1)
	go func() {
		req := &structs.VMImageSourceRequest{
			AllocID:      alloc.ID,
			Task:         task,
			MinIndex:     alloc.ModifyIndex,
			QueryOptions: structs.QueryOptions{Region: h.region, AuthToken: h.nodeSecret},
		}
		var resp structs.VMImageSourceResponse
		err := h.rpc.RPC("VM.ImageSource", req, &resp)
		if err == nil && resp.Image == nil {
			err = errors.New("the answer has no source of the image")
		}
		done <- result{resp.Image, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-done:
		return r.image, r.err
	}
}

// imageError returns the error of a start for the task runner, with its event. It does not
// wrap err, whose text can have the address of the image.
func imageError(err error, hidden *addressFilter) error {
	recoverable := true // most errors of a load are those of a network
	if known := structs.Recoverable(nil); errors.As(err, &known) {
		recoverable = known.IsRecoverable()
	}
	err = structs.NewRecoverableError(errors.New(hidden.clean(err.Error())), recoverable)
	return NewHookError(err, structs.NewTaskEvent(structs.TaskDriverFailure).SetDriverError(err))
}

// imageProgress makes events of the texts of one load: the first one at once, then the
// latest one after imageProgressInterval.
type imageProgress struct {
	event func(old, event *structs.TaskEvent)

	mu     sync.Mutex
	last   *structs.TaskEvent // the last event of the load
	lastAt time.Time
	text   string      // the latest one, also if it has no event yet
	timer  *time.Timer // set while text waits for its event
	closed bool
}

func (p *imageProgress) report(text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || text == "" {
		return
	}
	p.text = text
	if p.timer != nil {
		return
	}
	if wait := imageProgressInterval - time.Since(p.lastAt); p.last != nil && wait > 0 {
		p.timer = time.AfterFunc(wait, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if !p.closed {
				p.emit()
			}
		})
		return
	}
	p.emit()
}

// close makes an event of the last text, if it has none yet. There is no other one after it.
func (p *imageProgress) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.timer != nil {
		p.timer.Stop()
		p.emit()
	}
}

// emit makes an event of the latest text, unless the last one says the same. The caller
// holds mu.
func (p *imageProgress) emit() {
	p.timer = nil
	if p.last != nil && p.last.DriverMessage == p.text {
		return
	}
	event := structs.NewTaskEvent(structs.TaskDriverMessage).SetDriverMessage(p.text)
	p.event(p.last, event)
	p.last, p.lastAt = event, time.Now()
}

// anyAddress finds each address in a text, also one that the server of the image redirected
// to: that can be signed.
var anyAddress = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

const hiddenAddress = "<address>"

// addressFilter keeps the address of an image out of texts, because it can hold a password.
type addressFilter struct {
	mu    sync.Mutex
	parts []string // of the addresses that the driver knows, in the order to look for them
}

// add makes clean hide the parts of the address too. One of them alone gives the password
// away, and an address can have characters at which anyAddress ends.
func (f *addressFilter) add(address string) {
	parts := []string{address}
	if u, err := url.Parse(address); err == nil {
		parts = append(parts, u.String(), u.RequestURI(), u.Path, u.RawQuery)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, part := range parts {
		if len(part) > 1 { // not the path "/"
			// The error of an HTTP client has the address in quotes
			f.parts = append(f.parts, part, strings.Trim(strconv.Quote(part), `"`))
		}
	}
}

func (f *addressFilter) clean(text string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, part := range f.parts {
		text = strings.ReplaceAll(text, part, hiddenAddress)
	}
	return anyAddress.ReplaceAllString(text, hiddenAddress)
}

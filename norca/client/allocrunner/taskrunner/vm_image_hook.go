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
)

var _ interfaces.TaskPrestartHook = (*vmImageHook)(nil)

// vmImageHook has the driver load the image of the task before each start. Only a task
// whose driver is a drivers.ImagePreparer has it.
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

	hidden := &addressFilter{}
	progress := &imageProgress{event: h.event}
	begin := time.Now()
	returned := make(chan struct{})
	go h.warnOfLongEnd(ctx, returned, req.Task)
	err := h.driver.PrepareImage(ctx, &drivers.ImageRequest{
		AllocID: req.Alloc.ID,
		Task:    req.Task.Name,
		Config:  req.Task.Config,
		Source: func(ctx context.Context) (*structs.VMImageSource, error) {
			image, err := h.source(ctx, req.Alloc.ID, req.Task.Name)
			if err == nil {
				hidden.add(image.URL)
			}
			return image, err
		},
		Progress: func(text string) { progress.report(hidden.clean(text)) },
	})
	close(returned)
	progress.close()

	switch {
	case ctx.Err() != nil:
		// The task is killed or the client shuts down. The task runner looks at that after
		// the hooks and does not start the task. An error would count as a failed start.
		return nil
	case err != nil:
		return imageError(err, hidden)
	}
	h.logger.Debug("the image is on the host", "duration", time.Since(begin))
	return nil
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

// source asks the servers for the source of the image. The RPC cannot be cancelled, so it
// runs on a goroutine of its own, which ends with it.
func (h *vmImageHook) source(ctx context.Context, allocID, task string) (*structs.VMImageSource, error) {
	type result struct {
		image *structs.VMImageSource
		err   error
	}
	done := make(chan result, 1)
	go func() {
		req := &structs.VMImageSourceRequest{
			AllocID:      allocID,
			Task:         task,
			QueryOptions: structs.QueryOptions{Region: h.region, AuthToken: h.nodeSecret},
		}
		var resp structs.VMImageSourceResponse
		err := h.rpc.RPC("VM.ImageSource", req, &resp)
		done <- result{resp.Image, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-done:
		switch {
		case r.err != nil:
			return nil, imageSourceError(r.err)
		case r.image == nil:
			return nil, structs.NewRecoverableError(errors.New("the servers answered without a source of the image"), true)
		}
		return r.image, nil
	}
}

// imageSourceError returns the error of the servers without its code. What they refuse or
// do not have, they do not give to a new try either. All other errors can pass: there is no
// leader, or no server can be reached.
func imageSourceError(err error) error {
	refused := structs.IsErrPermissionDenied(err)
	if code, msg, ok := structs.CodeFromRPCCodedErr(err); ok {
		refused = code == http.StatusNotFound || code == http.StatusForbidden
		err = errors.New(msg)
	}
	return structs.NewRecoverableError(err, !refused)
}

// imageError returns the error of a load for the task runner, with its event. It does not
// wrap err, whose text can have the address of the image.
func imageError(err error, hidden *addressFilter) error {
	recoverable := true // most errors of a load are those of a network
	if known := structs.Recoverable(nil); errors.As(err, &known) {
		recoverable = known.IsRecoverable()
	}
	err = structs.NewRecoverableError(errors.New(hidden.clean(fmt.Sprintf("failed to load the image: %v", err))), recoverable)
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

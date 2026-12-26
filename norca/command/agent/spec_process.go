// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/helper/boundedproc"
	"github.com/bacanoo-io/norca/norca/helper/subproc"
	"github.com/dustin/go-humanize"
)

// The process of the files (specProcess): the agent parses a job file, or a
// file of external services, that a request brings in a process of its own, this
// binary run again. The parsers call themselves for each level of nesting, and
// a job file has variables and functions, so a short file can ask for any
// amount of stack, memory or time. In its own process that ends the request,
// not the agent. There is one process for each file, and only a few at a time.
const (
	// specProcess is the first argument of the process.
	specProcess = "parse-spec"

	// specMaxBody is the size of a request with a file.
	specMaxBody = 8 << 20
	// specMaxAnswer is the size of the answer to one.
	specMaxAnswer = 32 << 20
	// specMemory is the memory of a process, on top of what it has when it
	// starts.
	specMemory = 512 << 20
	// specTime is the time of a process.
	specTime = 10 * time.Second
	// specWait is how long a request waits for its turn.
	specWait = 20 * time.Second
)

// specSlots has a place for each process that may run at a time, for all HTTP
// servers of the agent.
var specSlots = make(chan struct{}, 4)

// specRequest is what the process reads from its stdin.
type specRequest struct {
	Job      *api.JobsParseRequest
	External *api.ExternalServiceParseRequest
	Pretty   bool
}

// The first byte of what the process writes to its stdout says what follows.
const (
	specAnswer = '+' // the body of the response
	specError  = '-' // why the file is refused
)

func init() {
	subproc.Do(specProcess, func() int {
		if err := serveSpec(os.Stdin, os.Stdout); err != nil {
			subproc.Print("%v", err)
			return subproc.ExitFailure
		}
		return subproc.ExitSuccess
	})
}

// serveSpec is the process: it parses the file of one request.
func serveSpec(stdin io.Reader, stdout io.Writer) error {
	if err := boundedproc.Limit(specMemory); err != nil {
		return fmt.Errorf("setting the limits: %w", err)
	}
	if !boundedproc.MemoryLimited {
		boundedproc.Watch(specMemory)
	}
	// The agent kills the process in time, but it may be gone.
	time.AfterFunc(specTime+5*time.Second, func() { os.Exit(subproc.ExitTimeout) })

	var in specRequest
	if err := json.NewDecoder(stdin).Decode(&in); err != nil {
		return fmt.Errorf("reading the request: %w", err)
	}

	var out any
	var err error
	if in.External != nil {
		out, err = parseExternalServices(in.External)
	} else {
		out, err = parseJobFile(in.Job)
	}

	var answer []byte
	if err == nil {
		answer, err = encodeJSON(out, in.Pretty)
	}
	if err != nil {
		_, err = io.WriteString(stdout, string(specError)+err.Error())
		return err
	}
	_, err = stdout.Write(append([]byte{specAnswer}, answer...))
	return err
}

// parseSpec parses the file of a request in a process and writes the response.
// An error is one of the file, unless it has a code of its own.
func parseSpec(resp http.ResponseWriter, req *http.Request, in *specRequest) error {
	in.Pretty = wantsPretty(req)
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}

	turn, cancel := context.WithTimeout(req.Context(), specWait)
	defer cancel()
	select {
	case specSlots <- struct{}{}:
		defer func() { <-specSlots }()
	case <-turn.Done():
		return CodedError(http.StatusTooManyRequests, "the agent parses too many files, try again later")
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding the norca binary: %w", err)
	}
	answer, err := runSpecProcess(req.Context(), exe, raw)
	if err != nil {
		return err
	}
	if answer[0] == specError {
		return CodedError(http.StatusBadRequest, string(answer[1:]))
	}
	resp.Header().Set("Content-Type", "application/json")
	_, _ = resp.Write(answer[1:])
	return nil
}

// runSpecProcess gives a request to a process and returns its answer, which is
// not empty.
func runSpecProcess(ctx context.Context, exe string, in []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, specTime, errSpecTime)
	defer cancel()

	stdout := &specOutput{full: cancel}
	stderr := &boundedproc.Stderr{}
	cmd := exec.CommandContext(ctx, exe, specProcess)
	// The process does not get the environment of the agent, but for the PATH,
	// which the packages of the binary may look at when they start. Two threads
	// are enough to parse, and leave the other processors to the agent.
	cmd.Env = []string{"GOMAXPROCS=2", "PATH=" + os.Getenv("PATH")}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), stdout, stderr
	cmd.WaitDelay = time.Second

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the process that parses the file: %w", err)
	}
	err := cmd.Wait()

	kind, detail := boundedproc.Cause(stderr.String())
	switch {
	case stdout.isFull:
		return nil, CodedError(http.StatusBadRequest, fmt.Sprintf("the result of the file is larger than %s", humanize.IBytes(specMaxAnswer)))
	case errors.Is(context.Cause(ctx), errSpecTime):
		return nil, CodedError(http.StatusBadRequest, errSpecTime.Error())
	case ctx.Err() != nil:
		return nil, ctx.Err() // the client has gone
	case errors.Is(kind, boundedproc.ErrStack):
		return nil, CodedError(http.StatusBadRequest, "the file is nested too deep: its parser ended with a stack overflow")
	case errors.Is(kind, boundedproc.ErrMemory):
		return nil, CodedError(http.StatusBadRequest, fmt.Sprintf("the file needs more than %s of memory", humanize.IBytes(specMemory)))
	case err != nil:
		return nil, fmt.Errorf("the process that parses the file ended with %v: %s", err, detail)
	case stdout.buf.Len() == 0:
		return nil, errors.New("the process that parses the file ended without an answer")
	}
	return stdout.buf.Bytes(), nil
}

var errSpecTime = fmt.Errorf("the file takes longer than %s to parse", specTime)

// specOutput keeps an answer of up to specMaxAnswer, and ends the process of a
// longer one.
type specOutput struct {
	buf    bytes.Buffer
	full   func()
	isFull bool
}

func (o *specOutput) Write(p []byte) (int, error) {
	if o.buf.Len()+len(p) > specMaxAnswer {
		o.isFull = true
		o.full()
		return 0, errors.New("the answer is too large")
	}
	return o.buf.Write(p)
}

// decodeSpecBody is decodeBody for a request with a file, whose size is
// bounded.
func decodeSpecBody(resp http.ResponseWriter, req *http.Request, out any) error {
	if req.Body != http.NoBody {
		req.Body = http.MaxBytesReader(resp, req.Body, specMaxBody)
	}
	err := decodeBody(req, out)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return CodedError(http.StatusRequestEntityTooLarge, fmt.Sprintf("the request is larger than %s", humanize.IBytes(specMaxBody)))
	case err != nil:
		return CodedError(http.StatusBadRequest, err.Error())
	}
	return nil
}

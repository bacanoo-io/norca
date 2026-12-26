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
	"math"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/helper/boundedproc"
	"github.com/bacanoo-io/norca/norca/helper/subproc"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/dustin/go-humanize"
)

// The process of the files (specProcess): the agent parses a job file, or a
// file of external services, that a request brings in a process of its own, this
// binary run again. The parsers call themselves for each level of nesting, and
// a job file has variables and functions, so a short file can ask for any
// amount of stack, memory or time. In its own process that ends the request,
// not the agent. There is one process for each file, and only a few at a time.
//
// Its command line is specProcess, its memory in bytes, on top of what it has
// when it starts, and its time.
const specProcess = "parse-spec"

// specParser parses the files of the requests, for all HTTP servers of the
// agent.
type specParser struct {
	limits config.ParseLimits
	slots  chan struct{} // one place for each process that may run at a time
}

// newSpecParser returns the parser with the parse_* limits of the agent.
func newSpecParser(limits config.Limits) (*specParser, error) {
	parsed, err := limits.Parse()
	if err != nil {
		return nil, err
	}
	return &specParser{limits: parsed, slots: make(chan struct{}, parsed.Concurrent)}, nil
}

// maxWait is how long a request waits for its turn: as long as two files may
// take.
func (p *specParser) maxWait() time.Duration { return 2 * p.limits.Time }

// maxAnswer is the size of the answer to a file. The JSON of a job has all
// fields, also those that the file does not set.
func (p *specParser) maxAnswer() int64 {
	return min(p.limits.RequestSize, math.MaxInt64/4) * 4
}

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
		if err := serveSpec(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			subproc.Print("%v", err)
			return subproc.ExitFailure
		}
		return subproc.ExitSuccess
	})
}

// serveSpec is the process: it parses the file of one request.
func serveSpec(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: %s <bytes of memory> <time>", specProcess)
	}
	memory, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil || memory <= 0 {
		return fmt.Errorf("the memory must be a positive number of bytes, not %q", args[0])
	}
	limit, err := time.ParseDuration(args[1])
	if err != nil {
		return err
	}
	if err := boundedproc.Limit(memory); err != nil {
		return fmt.Errorf("setting the limits: %w", err)
	}
	if !boundedproc.MemoryLimited {
		boundedproc.Watch(memory)
	}
	// The agent kills the process in time, but it may be gone.
	time.AfterFunc(limit+5*time.Second, func() { os.Exit(subproc.ExitTimeout) })

	var in specRequest
	if err := json.NewDecoder(stdin).Decode(&in); err != nil {
		return fmt.Errorf("reading the request: %w", err)
	}

	var out any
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

// parse parses the file of a request in a process and writes the response.
// An error is one of the file, unless it has a code of its own.
func (p *specParser) parse(resp http.ResponseWriter, req *http.Request, in *specRequest) error {
	in.Pretty = wantsPretty(req)
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}

	turn, cancel := context.WithTimeout(req.Context(), p.maxWait())
	defer cancel()
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-turn.Done():
		return CodedError(http.StatusTooManyRequests, "the agent parses too many files, try again later ("+specSetting("concurrent")+")")
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding the norca binary: %w", err)
	}
	answer, err := p.run(req.Context(), exe, raw)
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

// run gives a request to a process and returns its answer, which is
// not empty.
func (p *specParser) run(ctx context.Context, exe string, in []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, p.limits.Time, errSpecTime)
	defer cancel()

	stdout := &specOutput{limit: p.maxAnswer(), full: cancel}
	stderr := &boundedproc.Stderr{}
	cmd := exec.CommandContext(ctx, exe, specProcess, strconv.FormatInt(p.limits.Memory, 10), p.limits.Time.String())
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
		return nil, CodedError(http.StatusBadRequest, fmt.Sprintf("the result of the file is larger than %s, four times %s", specSize(p.maxAnswer()), specSetting("request_size")))
	case errors.Is(context.Cause(ctx), errSpecTime):
		return nil, CodedError(http.StatusBadRequest, fmt.Sprintf("the file takes longer than %s to parse (%s)", p.limits.Time, specSetting("time")))
	case ctx.Err() != nil:
		return nil, ctx.Err() // the client has gone
	case errors.Is(kind, boundedproc.ErrStack):
		return nil, CodedError(http.StatusBadRequest, "the file is nested too deep: its parser ended with a stack overflow")
	case errors.Is(kind, boundedproc.ErrMemory):
		return nil, CodedError(http.StatusBadRequest, fmt.Sprintf("the file needs more than %s of memory (%s)", specSize(p.limits.Memory), specSetting("memory")))
	case err != nil:
		return nil, fmt.Errorf("the process that parses the file ended with %v: %s", err, detail)
	case stdout.buf.Len() == 0:
		return nil, errors.New("the process that parses the file ended without an answer")
	}
	return stdout.buf.Bytes(), nil
}

// errSpecTime is the cause of the end of a process that took too long.
var errSpecTime = errors.New("the time of the process is over")

// specSetting names the setting of a limit in the error of a file past it.
func specSetting(name string) string {
	return "limits.parse_max_" + name + " of the agent configuration"
}

// specSize is a size for a person.
func specSize(n int64) string { return humanize.IBytes(uint64(n)) }

// specOutput keeps an answer of up to limit bytes, and ends the process of a
// longer one.
type specOutput struct {
	buf    bytes.Buffer
	limit  int64
	full   func()
	isFull bool
}

func (o *specOutput) Write(p []byte) (int, error) {
	if int64(o.buf.Len()+len(p)) > o.limit {
		o.isFull = true
		o.full()
		return 0, errors.New("the answer is too large")
	}
	return o.buf.Write(p)
}

// decodeBody is the function decodeBody for a request with a file, whose size is
// bounded.
func (p *specParser) decodeBody(resp http.ResponseWriter, req *http.Request, out any) error {
	if req.Body != http.NoBody {
		req.Body = http.MaxBytesReader(resp, req.Body, p.limits.RequestSize)
	}
	err := decodeBody(req, out)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return CodedError(http.StatusRequestEntityTooLarge, fmt.Sprintf("the request is larger than %s (%s)", specSize(p.limits.RequestSize), specSetting("request_size")))
	case err != nil:
		return CodedError(http.StatusBadRequest, err.Error())
	}
	return nil
}

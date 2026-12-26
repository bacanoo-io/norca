// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/docker/docker/pkg/ioutils"
	"github.com/hashicorp/go-msgpack/codec"
	"golang.org/x/sync/errgroup"
)

func (s *HTTPServer) EventStream(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	if req.Method != http.MethodGet {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}

	query := req.URL.Query()

	indexStr := query.Get("index")
	if indexStr == "" {
		indexStr = "0"
	}
	index, err := strconv.Atoi(indexStr)
	if err != nil {
		return nil, CodedError(400, fmt.Sprintf("Unable to parse index: %v", err))
	}

	// exact=true requires every event from index on to be delivered; if
	// the server cannot guarantee that it responds with 410 (Gone) and the
	// client has to resynchronize.
	exact := false
	if exactStr := query.Get("exact"); exactStr != "" {
		exact, err = strconv.ParseBool(exactStr)
		if err != nil {
			return nil, CodedError(400, fmt.Sprintf("Unable to parse exact: %v", err))
		}
		if exact && index <= 0 {
			return nil, CodedError(400, "exact requires a positive index")
		}
	}

	topics, err := parseEventTopics(query)
	if err != nil {
		return nil, CodedError(400, fmt.Sprintf("Invalid topic query: %v", err))
	}

	args := &structs.EventStreamRequest{
		Topics:              topics,
		Index:               index,
		StartExactlyAtIndex: exact,
	}
	resp.Header().Set("Content-Type", "application/json")
	resp.Header().Set("Cache-Control", "no-cache")

	// Set region, namespace and authtoken to args
	if s.parse(resp, req, &args.QueryOptions.Region, &args.QueryOptions) {
		return nil, nil
	}

	// Determine the RPC handler to use to find a server
	var handler structs.StreamingRpcHandler
	var handlerErr error
	if server := s.agent.Server(); server != nil {
		handler, handlerErr = server.StreamingRpcHandler("Event.Stream")
	} else if client := s.agent.Client(); client != nil {
		handler, handlerErr = client.RemoteStreamingRpcHandler("Event.Stream")
	} else {
		handlerErr = fmt.Errorf("misconfigured connection")
	}

	if handlerErr != nil {
		return nil, CodedError(500, handlerErr.Error())
	}

	httpPipe, handlerPipe := net.Pipe()
	decoder := codec.NewDecoder(httpPipe, structs.MsgpackHandle)
	encoder := codec.NewEncoder(httpPipe, structs.MsgpackHandle)

	// Create a goroutine that closes the pipe if the connection closes
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	go func() {
		<-ctx.Done()
		httpPipe.Close()
	}()

	// Create an output that gets flushed on every write
	output := ioutils.NewWriteFlusher(resp)
	rc := http.NewResponseController(resp)

	// send request and decode events
	errs, errCtx := errgroup.WithContext(ctx)
	errs.Go(func() error {
		defer cancel()

		// Send the request
		if err := encoder.Encode(args); err != nil {
			return CodedError(500, err.Error())
		}

		for {
			select {
			case <-errCtx.Done():
				return nil
			default:
			}

			// Decode the response
			var res structs.EventStreamWrapper
			if err := decoder.Decode(&res); err != nil {
				return CodedError(500, err.Error())
			}
			decoder.Reset(httpPipe)

			if err := res.Error; err != nil {
				if err.Code != nil {
					if res.MissingIndex != 0 {
						resp.Header().Set("X-Norca-Index", strconv.FormatUint(res.MissingIndex, 10))
					}
					return CodedError(int(*err.Code), err.Error())
				}
			}

			// Flush json entry to response; each entry is its own line
			// according to ndjson.org
			if err := writeStreamedEvent(rc, output, res.Event.Data, eventStreamWriteTimeout); err != nil {
				return CodedError(500, err.Error())
			}
		}
	})

	// invoke handler
	handler(handlerPipe)
	cancel()

	codedErr := errs.Wait()
	if codedErr != nil && strings.Contains(codedErr.Error(), io.ErrClosedPipe.Error()) {
		codedErr = nil
	}

	return nil, codedErr
}

// eventStreamWriteTimeout is how long one event may take to reach the client
// of an event stream. A client that stops reading, but keeps its connection,
// would otherwise block the handler for good, and its subscription would
// keep every event published since in memory.
const eventStreamWriteTimeout = 30 * time.Second

// writeStreamedEvent writes one event and its line end to the client of an
// event stream, within timeout. The deadline is cleared once the write
// succeeds, so it bounds only a write in progress: a stream may have nothing
// but a heartbeat to send for longer than timeout, and on HTTP/2 a deadline
// that passes resets the stream even with no write in progress.
func writeStreamedEvent(rc *http.ResponseController, w io.Writer, data []byte, timeout time.Duration) error {
	if err := setStreamWriteDeadline(rc, time.Now().Add(timeout)); err != nil {
		return err
	}
	if _, err := io.Copy(w, bytes.NewReader(data)); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "\n"); err != nil {
		return err
	}
	return setStreamWriteDeadline(rc, time.Time{})
}

// setStreamWriteDeadline sets the write deadline of the response; the zero
// time clears it. A response writer without deadlines is not an error.
func setStreamWriteDeadline(rc *http.ResponseController, deadline time.Time) error {
	if err := rc.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

func parseEventTopics(query url.Values) (map[structs.Topic][]string, error) {
	raw, ok := query["topic"]
	if !ok {
		return allTopics(), nil
	}
	topics := make(map[structs.Topic][]string)

	for _, topic := range raw {
		k, v, err := parseTopic(topic)
		if err != nil {
			return nil, fmt.Errorf("error parsing topics: %w", err)
		}

		topics[structs.Topic(k)] = append(topics[structs.Topic(k)], v)
	}
	return topics, nil
}

func parseTopic(topic string) (string, string, error) {
	parts := strings.Split(topic, ":")
	// infer wildcard if only given a topic
	if len(parts) == 1 {
		return topic, "*", nil
	} else if len(parts) != 2 {
		return "", "", fmt.Errorf("Invalid key value pair for topic, topic: %s", topic)
	}
	return parts[0], parts[1], nil
}

func allTopics() map[structs.Topic][]string {
	return map[structs.Topic][]string{"*": {"*"}}
}

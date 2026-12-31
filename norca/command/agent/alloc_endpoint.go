// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/golang/snappy"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/go-msgpack/codec"
)

const (
	allocNotFoundErr    = "allocation not found"
	resourceNotFoundErr = "resource not found"
)

func (s *HTTPServer) AllocsRequest(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	if req.Method != http.MethodGet {
		return nil, CodedError(405, ErrInvalidMethod)
	}

	args := structs.AllocListRequest{}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}

	// Parse resources and task_states field selection
	resources, err := parseBool(req, "resources")
	if err != nil {
		return nil, err
	}
	taskStates, err := parseBool(req, "task_states")
	if err != nil {
		return nil, err
	}

	if resources != nil || taskStates != nil {
		args.Fields = structs.NewAllocStubFields()
		if resources != nil {
			args.Fields.Resources = *resources
		}
		if taskStates != nil {
			args.Fields.TaskStates = *taskStates
		}
	}

	var out structs.AllocListResponse
	if err := s.agent.RPC("Alloc.List", &args, &out); err != nil {
		return nil, err
	}

	setMeta(resp, &out.QueryMeta)
	if out.Allocations == nil {
		out.Allocations = make([]*structs.AllocListStub, 0)
	}
	return out.Allocations, nil
}

func (s *HTTPServer) AllocSpecificRequest(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	// tokenize the suffix of the path to get the alloc id and find the action
	// invoked on the alloc id
	tokens := pathParts(req, "/v1/allocation/")
	if len(tokens) > 2 || len(tokens) < 1 {
		return nil, CodedError(404, resourceNotFoundErr)
	}
	allocID := tokens[0]

	if len(tokens) == 1 {
		return s.allocGet(allocID, resp, req)
	}

	switch tokens[1] {
	case "checks":
		return s.allocChecks(allocID, resp, req)
	case "stop":
		return s.allocStop(allocID, resp, req)
	case "evict":
		return s.allocEvict(allocID, resp, req)
	case "move":
		return s.allocMove(allocID, resp, req)
	case "services":
		return s.allocServiceRegistrations(resp, req, allocID)
	}

	return nil, CodedError(404, resourceNotFoundErr)
}

func (s *HTTPServer) allocGet(allocID string, resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	if req.Method != http.MethodGet {
		return nil, CodedError(405, ErrInvalidMethod)
	}

	args := structs.AllocSpecificRequest{
		AllocID: allocID,
	}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}

	var out structs.SingleAllocResponse
	if err := s.agent.RPC("Alloc.GetAlloc", &args, &out); err != nil {
		return nil, err
	}

	setMeta(resp, &out.QueryMeta)
	if out.Alloc == nil {
		return nil, CodedError(404, "alloc not found")
	}

	// Decode the payload if there is any

	alloc := out.Alloc
	if alloc.Job != nil && len(alloc.Job.Payload) != 0 {
		decoded, err := snappy.Decode(nil, alloc.Job.Payload)
		if err != nil {
			return nil, err
		}
		alloc = alloc.Copy()
		alloc.Job.Payload = decoded
	}

	// Handle 0.12 ports upgrade path
	alloc = alloc.Copy()
	alloc.AllocatedResources.Canonicalize()

	return alloc, nil
}

func (s *HTTPServer) allocStop(allocID string, resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	if !(req.Method == "POST" || req.Method == "PUT") {
		return nil, CodedError(405, ErrInvalidMethod)
	}

	noShutdownDelay := false
	if noShutdownDelayQS := req.URL.Query().Get("no_shutdown_delay"); noShutdownDelayQS != "" {
		var err error
		noShutdownDelay, err = strconv.ParseBool(noShutdownDelayQS)
		if err != nil {
			return nil, fmt.Errorf("no_shutdown_delay value is not a boolean: %v", err)
		}
	}

	sr := &structs.AllocStopRequest{
		AllocID:         allocID,
		NoShutdownDelay: noShutdownDelay,
	}
	s.parseWriteRequest(req, &sr.WriteRequest)

	var out structs.AllocStopResponse
	rpcErr := s.agent.RPC("Alloc.Stop", &sr, &out)

	if rpcErr != nil {
		if structs.IsErrUnknownAllocation(rpcErr) {
			rpcErr = CodedError(404, allocNotFoundErr)
		}
		return nil, rpcErr
	}

	setIndex(resp, out.Index)
	return &out, nil
}

// allocServiceRegistrations returns a list of all service registrations
// assigned to the job identifier. It is callable via the
// /v1/allocation/:alloc_id/services HTTP API and uses the
// structs.AllocServiceRegistrationsRPCMethod RPC method.
func (s *HTTPServer) allocServiceRegistrations(
	resp http.ResponseWriter, req *http.Request, allocID string) (interface{}, error) {

	// The endpoint only supports GET requests.
	if req.Method != http.MethodGet {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}

	// Set up the request args and parse this to ensure the query options are
	// set.
	args := structs.AllocServiceRegistrationsRequest{AllocID: allocID}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}

	// Perform the RPC request.
	var reply structs.AllocServiceRegistrationsResponse
	if err := s.agent.RPC(structs.AllocServiceRegistrationsRPCMethod, &args, &reply); err != nil {
		return nil, err
	}

	setMeta(resp, &reply.QueryMeta)

	if reply.Services == nil {
		return nil, CodedError(http.StatusNotFound, allocNotFoundErr)
	}
	return reply.Services, nil
}

func (s *HTTPServer) ClientAllocRequest(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	// tokenize the suffix of the path to get the alloc id and find the action
	// invoked on the alloc id
	tokens := pathParts(req, "/v1/client/allocation/")
	if len(tokens) != 2 {
		return nil, CodedError(404, resourceNotFoundErr)
	}
	allocID := tokens[0]
	switch tokens[1] {
	case "checks":
		return s.allocChecks(allocID, resp, req)
	case "stats":
		return s.allocStats(allocID, resp, req)
	case "exec":
		return s.allocExec(allocID, resp, req)
	case "console":
		return s.allocConsole(allocID, resp, req)
	case "restart":
		return s.allocRestart(allocID, resp, req)
	case "gc":
		return s.allocGC(allocID, resp, req)
	case "signal":
		return s.allocSignal(allocID, resp, req)
	}

	return nil, CodedError(404, resourceNotFoundErr)
}

func (s *HTTPServer) ClientGCRequest(resp http.ResponseWriter, req *http.Request) (interface{}, error) {

	// Build the request and get the requested Node ID
	args := structs.NodeSpecificRequest{}
	if s.parse(resp, req, &args.QueryOptions.Region, &args.QueryOptions) {
		return nil, nil
	}
	parseNode(req, &args.NodeID)

	// Determine the handler to use
	useLocalClient, useClientRPC, useServerRPC := s.rpcHandlerForNode(args.NodeID)

	// Make the RPC
	var reply structs.GenericResponse
	var rpcErr error
	if useLocalClient {
		rpcErr = s.agent.Client().ClientRPC("Allocations.GarbageCollectAll", &args, &reply)
	} else if useClientRPC {
		rpcErr = s.agent.Client().RPC("ClientAllocations.GarbageCollectAll", &args, &reply)
	} else if useServerRPC {
		rpcErr = s.agent.Server().RPC("ClientAllocations.GarbageCollectAll", &args, &reply)
	} else {
		rpcErr = CodedError(400, "No local Node and node_id not provided")
	}

	if rpcErr != nil {
		if clientAllocRPCNotFound(rpcErr) {
			rpcErr = CodedError(404, rpcErr.Error())
		}
	}

	return nil, rpcErr
}

func (s *HTTPServer) allocRestart(allocID string, resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	// Build the request and parse the ACL token
	args := structs.AllocRestartRequest{
		AllocID:  allocID,
		TaskName: "",
	}
	if s.parse(resp, req, &args.QueryOptions.Region, &args.QueryOptions) {
		return nil, nil
	}

	// Explicitly parse the body separately to disallow overriding AllocID in req Body.
	var reqBody struct {
		TaskName string
		AllTasks bool
	}
	err := json.NewDecoder(req.Body).Decode(&reqBody)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if reqBody.TaskName != "" {
		args.TaskName = reqBody.TaskName
	}
	if reqBody.AllTasks {
		args.AllTasks = reqBody.AllTasks
	}

	// Determine the handler to use
	useLocalClient, useClientRPC, useServerRPC := s.rpcHandlerForAlloc(allocID)

	// Make the RPC
	var reply structs.GenericResponse
	var rpcErr error
	if useLocalClient {
		rpcErr = s.agent.Client().ClientRPC("Allocations.Restart", &args, &reply)
	} else if useClientRPC {
		rpcErr = s.agent.Client().RPC("ClientAllocations.Restart", &args, &reply)
	} else if useServerRPC {
		rpcErr = s.agent.Server().RPC("ClientAllocations.Restart", &args, &reply)
	} else {
		rpcErr = CodedError(400, "No local Node and node_id not provided")
	}

	if rpcErr != nil {
		if clientAllocRPCNotFound(rpcErr) {
			rpcErr = CodedError(404, rpcErr.Error())
		}
	}

	return reply, rpcErr
}

func (s *HTTPServer) allocGC(allocID string, resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	// Build the request and parse the ACL token
	args := structs.AllocSpecificRequest{
		AllocID: allocID,
	}
	if s.parse(resp, req, &args.QueryOptions.Region, &args.QueryOptions) {
		return nil, nil
	}

	// Determine the handler to use
	useLocalClient, useClientRPC, useServerRPC := s.rpcHandlerForAlloc(allocID)

	// Make the RPC
	var reply structs.GenericResponse
	var rpcErr error
	if useLocalClient {
		rpcErr = s.agent.Client().ClientRPC("Allocations.GarbageCollect", &args, &reply)
	} else if useClientRPC {
		rpcErr = s.agent.Client().RPC("ClientAllocations.GarbageCollect", &args, &reply)
	} else if useServerRPC {
		rpcErr = s.agent.Server().RPC("ClientAllocations.GarbageCollect", &args, &reply)
	} else {
		rpcErr = CodedError(400, "No local Node and node_id not provided")
	}

	if rpcErr != nil {
		if clientAllocRPCNotFound(rpcErr) {
			rpcErr = CodedError(404, rpcErr.Error())
		}
	}

	return nil, rpcErr
}

func (s *HTTPServer) allocSignal(allocID string, resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	if !(req.Method == "POST" || req.Method == "PUT") {
		return nil, CodedError(405, ErrInvalidMethod)
	}

	// Build the request and parse the ACL token
	args := structs.AllocSignalRequest{}
	err := decodeBody(req, &args)
	if err != nil {
		return nil, CodedError(400, fmt.Sprintf("Failed to decode body: %v", err))
	}
	if s.parse(resp, req, &args.QueryOptions.Region, &args.QueryOptions) {
		return nil, nil
	}
	args.AllocID = allocID

	// Determine the handler to use
	useLocalClient, useClientRPC, useServerRPC := s.rpcHandlerForAlloc(allocID)

	// Make the RPC
	var reply structs.GenericResponse
	var rpcErr error
	if useLocalClient {
		rpcErr = s.agent.Client().ClientRPC("Allocations.Signal", &args, &reply)
	} else if useClientRPC {
		rpcErr = s.agent.Client().RPC("ClientAllocations.Signal", &args, &reply)
	} else if useServerRPC {
		rpcErr = s.agent.Server().RPC("ClientAllocations.Signal", &args, &reply)
	} else {
		rpcErr = CodedError(400, "No local Node and node_id not provided")
	}

	if rpcErr != nil {
		if clientAllocRPCNotFound(rpcErr) {
			rpcErr = CodedError(404, rpcErr.Error())
		}
	}

	return reply, rpcErr
}

func (s *HTTPServer) allocStats(allocID string, resp http.ResponseWriter, req *http.Request) (interface{}, error) {

	// Build the request and parse the ACL token
	task := req.URL.Query().Get("task")
	args := cstructs.AllocStatsRequest{
		AllocID: allocID,
		Task:    task,
	}
	if s.parse(resp, req, &args.QueryOptions.Region, &args.QueryOptions) {
		return nil, nil
	}

	// Determine the handler to use
	useLocalClient, useClientRPC, useServerRPC := s.rpcHandlerForAlloc(allocID)

	// Make the RPC
	var reply cstructs.AllocStatsResponse
	var rpcErr error
	if useLocalClient {
		rpcErr = s.agent.Client().ClientRPC("Allocations.Stats", &args, &reply)
	} else if useClientRPC {
		rpcErr = s.agent.Client().RPC("ClientAllocations.Stats", &args, &reply)
	} else if useServerRPC {
		rpcErr = s.agent.Server().RPC("ClientAllocations.Stats", &args, &reply)
	} else {
		rpcErr = CodedError(400, "No local Node and node_id not provided")
	}

	if rpcErr != nil {
		if clientAllocRPCNotFound(rpcErr) {
			rpcErr = CodedError(404, rpcErr.Error())
		}
	}

	return reply.Stats, rpcErr
}

func (s *HTTPServer) allocChecks(allocID string, resp http.ResponseWriter, req *http.Request) (any, error) {
	// Build the request and parse the ACL token
	args := cstructs.AllocChecksRequest{
		AllocID: allocID,
	}
	if s.parse(resp, req, &args.QueryOptions.Region, &args.QueryOptions) {
		return nil, nil
	}

	// Determine the handler to use
	useLocalClient, useClientRPC, useServerRPC := s.rpcHandlerForAlloc(allocID)

	// Make the RPC
	var reply cstructs.AllocChecksResponse
	var rpcErr error
	switch {
	case useLocalClient:
		rpcErr = s.agent.Client().ClientRPC("Allocations.Checks", &args, &reply)
	case useClientRPC:
		rpcErr = s.agent.Client().RPC("ClientAllocations.Checks", &args, &reply)
	case useServerRPC:
		rpcErr = s.agent.Server().RPC("ClientAllocations.Checks", &args, &reply)
	default:
		rpcErr = CodedError(400, "No local Node and node_id not provided")
	}

	if rpcErr != nil {
		if clientAllocRPCNotFound(rpcErr) {
			rpcErr = CodedError(404, rpcErr.Error())
		}
	}

	return reply.Results, rpcErr
}

func (s *HTTPServer) allocExec(allocID string, resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	// Build the request and parse the ACL token
	task := req.URL.Query().Get("task")
	cmdJsonStr := req.URL.Query().Get("command")
	var command []string
	err := json.Unmarshal([]byte(cmdJsonStr), &command)
	if err != nil {
		// this shouldn't happen, []string is always be serializable to json
		return nil, fmt.Errorf("failed to marshal command into json: %v", err)
	}

	ttyB := false
	if tty := req.URL.Query().Get("tty"); tty != "" {
		ttyB, err = strconv.ParseBool(tty)
		if err != nil {
			return nil, fmt.Errorf("tty value is not a boolean: %v", err)
		}
	}

	args := cstructs.AllocExecRequest{
		AllocID: allocID,
		Task:    task,
		Cmd:     command,
		Tty:     ttyB,
	}
	if s.parse(resp, req, &args.QueryOptions.Region, &args.QueryOptions) {
		return nil, nil
	}

	conn, err := s.upgradeExec(resp, req, &args.QueryOptions)
	if err != nil {
		return nil, err
	}
	// The connection is hijacked: nothing closes it but this handler, on
	// every way out (Norca).
	defer conn.Close()

	return s.execStreamImpl(conn, "Allocations.Exec", allocID, &args, wsLimits{})
}

// upgradeExec makes the connection of an exec or console request a websocket,
// and reads the handshake message with the ACL token if the client sends one.
// The caller closes the connection, unless there is an error.
func (s *HTTPServer) upgradeExec(resp http.ResponseWriter, req *http.Request, q *structs.QueryOptions) (*websocket.Conn, error) {
	conn, err := s.wsUpgrader.Upgrade(resp, req, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to upgrade connection: %v", err)
	}

	if err := readWsHandshakeWithin(conn, wsHandshakeTimeout, req, q); err != nil {
		conn.WriteMessage(websocket.CloseMessage,
			websocket.FormatCloseMessage(toWsCode(400), wsCloseReason(err.Error())))
		conn.Close()
		return nil, err
	}

	// The input frames of the session have a size limit, limits
	// exec_max_frame_bytes (Norca); 0 is no limit, for the websocket too.
	// They are read while the exec RPC checks the ACL token, so without a
	// limit a client that has no valid token could have the agent take in
	// a frame of any size before the RPC refuses it. The websocket refuses
	// a larger frame itself, as it does a handshake message that is too
	// large (readWsHandshakeWithin); forwardExecInput ends the session then.
	conn.SetReadLimit(s.execMaxFrameBytes)
	return conn, nil
}

// wsHandshakeTimeout is how long the exec handler waits for the handshake
// message of a client that asked for one with ws_handshake=true (Norca).
// The message carries the ACL token, so until it arrives the connection is
// open without authentication. The clients send it as soon as the websocket
// is open; 5s is what the agent gives a client for the TLS and the RPC
// handshake by default (limits https_handshake_timeout and
// rpc_handshake_timeout).
const wsHandshakeTimeout = 5 * time.Second

// wsHandshakeMaxBytes is the largest handshake message the exec handler
// reads (Norca). The message is read before any ACL token is checked, so its
// size is what a client without a token can make the agent take in. It is a
// JSON object of a version number and the token (wsHandshakeMessage). The
// token is the secret ID of an ACL token, 36 bytes, or a workload identity,
// a JWT signed with Ed25519: a few hundred bytes with usual names, growing
// with the names of the job and the task in it, which have no length limit.
// 16 KiB leaves room for a JWT of about 12000 bytes of claims.
const wsHandshakeMaxBytes = 16 << 10

// wsCloseReasonMaxBytes is the longest reason a websocket close frame can
// carry (Norca): a control frame has at most 125 bytes of payload (RFC 6455,
// section 5.5), and the close code takes the first two.
const wsCloseReasonMaxBytes = 123

// wsCloseReason makes a text fit to be the reason of a websocket close frame
// (Norca). The exec handler sends the text of an error as the reason, and
// the websocket refuses to write a close frame with a longer one: none went
// out then, and the client saw the connection end with no close code and no
// reason (1006) instead of the error. A longer text is cut between two
// characters and ends in "...", which counts in the limit. The reason has to
// be valid UTF-8 as well (RFC 6455, section 5.5.1), or the client fails the
// connection: bytes that are not are replaced with U+FFFD.
func wsCloseReason(text string) string {
	const ellipsis = "..."

	text = strings.ToValidUTF8(text, string(utf8.RuneError))
	if len(text) <= wsCloseReasonMaxBytes {
		return text
	}
	cut := wsCloseReasonMaxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + ellipsis
}

// readWsHandshakeWithin is readWsHandshake with a time limit on the read of
// the handshake message (Norca): without one a client that never sends it
// holds the connection, its goroutine and its slot of
// http_max_conns_per_client for as long as it likes, with no ACL token
// checked. The limit ends with the handshake: the session after it has none.
//
// The handshake message has a size limit too, wsHandshakeMaxBytes. The
// websocket refuses a longer one itself: when the frames of the message add
// up to more, it sends the close frame "message too big" without reading
// the rest and fails the read with websocket.ErrReadLimit, which is
// returned wrapped (after that close frame the connection sends no second
// one). This limit ends with the handshake as well: the messages of the
// session are not limited, as before.
func readWsHandshakeWithin(conn *websocket.Conn, limit time.Duration, req *http.Request, q *structs.QueryOptions) error {
	if err := conn.SetReadDeadline(time.Now().Add(limit)); err != nil {
		return err
	}
	conn.SetReadLimit(wsHandshakeMaxBytes)
	if err := readWsHandshake(conn.ReadJSON, req, q); err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return fmt.Errorf("no handshake message within %s", limit)
		}
		if errors.Is(err, websocket.ErrReadLimit) {
			return fmt.Errorf("handshake message larger than %d bytes: %w", wsHandshakeMaxBytes, err)
		}
		return err
	}
	// 0 is no limit, which a new connection has
	conn.SetReadLimit(0)
	return conn.SetReadDeadline(time.Time{})
}

// readWsHandshake reads the websocket handshake message and sets
// query authentication token, if request requires a handshake
func readWsHandshake(readFn func(interface{}) error, req *http.Request, q *structs.QueryOptions) error {

	// Avoid handshake if request doesn't require one
	if hv := req.URL.Query().Get("ws_handshake"); hv == "" {
		return nil
	} else if h, err := strconv.ParseBool(hv); err != nil {
		return fmt.Errorf("ws_handshake value is not a boolean: %v", err)
	} else if !h {
		return nil
	}

	var h wsHandshakeMessage
	err := readFn(&h)
	if err != nil {
		return err
	}

	supportedWSHandshakeVersion := 1
	if h.Version != supportedWSHandshakeVersion {
		return fmt.Errorf("unexpected handshake value: %v", h.Version)
	}

	q.AuthToken = h.AuthToken
	return nil
}

type wsHandshakeMessage struct {
	Version   int    `json:"version"`
	AuthToken string `json:"auth_token"`
}

// execStreamImpl connects the websocket with the streaming RPC method, whose
// first message is args.
func (s *HTTPServer) execStreamImpl(ws *websocket.Conn, method, allocID string, args any, limits wsLimits) (interface{}, error) {
	// Get the correct handler
	localClient, remoteClient, localServer := s.rpcHandlerForAlloc(allocID)
	var handler structs.StreamingRpcHandler
	var handlerErr error
	if localClient {
		handler, handlerErr = s.agent.Client().StreamingRpcHandler(method)
	} else if remoteClient {
		handler, handlerErr = s.agent.Client().RemoteStreamingRpcHandler(method)
	} else if localServer {
		handler, handlerErr = s.agent.Server().StreamingRpcHandler(method)
	}

	if handlerErr != nil {
		return nil, CodedError(500, handlerErr.Error())
	}
	return s.streamToWs(ws, handler, method, args, limits)
}

// wsLimits are how long a session waits for a user who takes nothing. 0 is no
// limit.
type wsLimits struct {
	message time.Duration // for one message
	end     time.Duration // for the last message, and then for a sign of the user
	leave   time.Duration // for the user to leave, after the last message
	refused time.Duration // in place of leave, if the session never had output
}

// streamToWs connects the websocket with a streaming RPC until that has ended
// and the user has got all, or is over one of the limits.
func (s *HTTPServer) streamToWs(ws *websocket.Conn, handler structs.StreamingRpcHandler, method string, args any,
	limits wsLimits) (interface{}, error) {

	// Create a pipe connecting the (possibly remote) handler to the http response
	httpPipe, handlerPipe := net.Pipe()
	decoder := codec.NewDecoder(httpPipe, structs.MsgpackHandle)
	encoder := codec.NewEncoder(httpPipe, structs.MsgpackHandle)

	// Create a goroutine that closes the pipe if the connection closes.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-ctx.Done()
		httpPipe.Close()

		// don't close ws - wait to drain messages
	}()

	// Both the streaming goroutine below and the error path at the end of
	// this function write to the websocket, so all writes go through wsw.
	wsw := &wsSyncWriter{ws: ws}

	// Create a channel that decodes the results
	errCh := make(chan HTTPCodedError, 2)
	inputEnded := make(chan struct{}) // closed when nobody reads ws any more
	var hadOutput atomic.Bool

	// stream response
	go func() {
		defer cancel()

		// Send the request
		if err := encoder.Encode(args); err != nil {
			close(inputEnded)
			errCh <- CodedError(500, err.Error())
			return
		}

		go func() {
			defer close(inputEnded)
			// The end of the input is a message like the others. When the
			// websocket can't be read any more, the user is gone, and the
			// command must not go on without them.
			defer cancel()
			forwardExecInput(encoder, ws, errCh)
		}()

		for {
			var res cstructs.StreamErrWrapper
			err := decoder.Decode(&res)
			if isClosedError(err) {
				wsw.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				errCh <- nil
				return
			}

			if err != nil {
				errCh <- CodedError(500, err.Error())
				return
			}
			decoder.Reset(httpPipe)

			if err := res.Error; err != nil {
				errCh <- streamErrCoded(err)
				return
			}

			hadOutput.Store(true)
			stop := closeAfter(ws, limits.message)
			err = wsw.WriteMessage(websocket.TextMessage, res.Payload)
			stop()
			if err != nil {
				errCh <- CodedError(500, err.Error())
				return
			}
		}
	}()

	// start streaming request to streaming RPC - returns when streaming completes or errors
	handler(handlerPipe)
	// stop streaming background goroutines for streaming - but not websocket activity
	cancel()
	stopLast := closeAfter(ws, limits.end)
	defer stopLast()
	// retrieve any error and/or wait until goroutine stop and close errCh connection before
	// closing websocket connection
	codedErr := <-errCh

	// we won't return an error on ws close, but at least make it available in
	// the logs so we can trace spurious disconnects
	if codedErr != nil {
		s.logger.Debug("alloc exec channel closed with error", "rpc_method", method, "error", codedErr)
	}

	if isClosedError(codedErr) {
		codedErr = nil
	} else if codedErr != nil {
		// The error may come from forwardExecInput while the streaming
		// goroutine is still writing output, so this write must be serialized
		// with it.
		wsw.WriteMessage(websocket.CloseMessage,
			websocket.FormatCloseMessage(toWsCode(codedErr.Code()), wsCloseReason(codedErr.Error())))
	}
	if limits.leave > 0 {
		stopLast()
		if !hadOutput.Load() {
			// Only the reason is on its way. A refused user needs no right to
			// come here, and must not hold the connection for long.
			limits.leave = limits.refused
		}
		awaitLeave(ws, inputEnded, limits)
	}
	// Close may be called concurrently with writes; it must not wait for the
	// write lock, so that it can unblock a write stuck on a stalled peer.
	ws.Close()

	return nil, codedErr
}

// closeAfter closes the connection after the limit, unless stop is called
// before. Close ends each read and write that waits.
func closeAfter(ws *websocket.Conn, limit time.Duration) (stop func()) {
	if limit == 0 {
		return func() {}
	}
	timer := time.AfterFunc(limit, func() { ws.Close() })
	return func() { timer.Stop() }
}

// awaitLeave waits after the last message until the user has left. What he has
// not read yet can still be on its way, and is lost if the connection is closed
// while something of him is unread. So it reads on, until limits.leave, or until
// he gives no sign for limits.end. inputEnded is closed when no other reads ws.
func awaitLeave(ws *websocket.Conn, inputEnded <-chan struct{}, limits wsLimits) {
	defer closeAfter(ws, limits.leave)()
	stop := closeAfter(ws, limits.end)
	<-inputEnded
	for {
		stop()
		stop = closeAfter(ws, limits.end)
		if _, _, err := ws.NextReader(); err != nil {
			stop()
			return
		}
	}
}

// wsSyncWriter serializes writes to a websocket connection. A gorilla
// websocket connection supports only one concurrent writer and panics with
// "concurrent write to websocket connection" when two goroutines write at the
// same time.
type wsSyncWriter struct {
	mu sync.Mutex
	ws *websocket.Conn
}

// WriteMessage writes a data or control message while holding the write lock.
func (w *wsSyncWriter) WriteMessage(messageType int, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ws.WriteMessage(messageType, data)
}

func toWsCode(httpCode int) int {
	switch httpCode {
	case 500:
		return websocket.CloseInternalServerErr
	default:
		// placeholder error code
		return websocket.ClosePolicyViolation
	}
}

func isClosedError(err error) bool {
	if err == nil {
		return false
	}

	// check if the websocket "error" is one of the benign "close" status codes
	if codedErr, ok := err.(HTTPCodedError); ok {
		return slices.ContainsFunc([]string{
			"close 1000", // CLOSE_NORMAL
			"close 1001", // CLOSE_GOING_AWAY
			"close 1005", // CLOSED_NO_STATUS
		}, func(s string) bool { return strings.Contains(codedErr.Error(), s) })
	}

	return err == io.EOF ||
		err == io.ErrClosedPipe ||
		strings.Contains(err.Error(), "closed") ||
		strings.Contains(err.Error(), "EOF")
}

// forwardExecInput forwards exec input (e.g. stdin) from websocket connection
// to the streaming RPC connection to client
//
// It returns when no more input can be read or forwarded: the caller has to end
// the session. That is also so after a frame over the read limit of ws (limits
// exec_max_frame_bytes), which the websocket has answered with "message too
// big" (1009) in a close frame by then.
func forwardExecInput(encoder *codec.Encoder, ws *websocket.Conn, errCh chan<- HTTPCodedError) {
	for {
		sf := &drivers.ExecTaskStreamingRequestMsg{}
		err := ws.ReadJSON(sf)
		if err == io.EOF {
			return
		}

		if errors.Is(err, websocket.ErrReadLimit) {
			errCh <- CodedError(http.StatusRequestEntityTooLarge,
				fmt.Sprintf("exec input frame over the limit (limits exec_max_frame_bytes): %v", err))
			return
		}
		if err != nil {
			errCh <- CodedError(500, err.Error())
			return
		}

		err = encoder.Encode(sf)
		if isClosedPipe(err) {
			// The stream has ended: the streaming goroutine reports how
			// (normally, or with the error of the RPC, e.g. an unknown
			// allocation), which this error must not replace.
			return
		}
		if err != nil {
			errCh <- CodedError(500, err.Error())
			return
		}
	}
}

// isClosedPipe reports a write to the RPC pipe after the stream was closed.
// The msgpack encoder wraps the error without keeping it, so the text is
// compared too.
func isClosedPipe(err error) bool {
	return err != nil && (errors.Is(err, io.ErrClosedPipe) || strings.Contains(err.Error(), io.ErrClosedPipe.Error()))
}

// clientAllocRPCNotFound reports whether the error of an RPC a server
// forwards to the client of an allocation means that something the request
// names is missing: the allocation, its node (a node that was collected
// still has allocations in the state for a while), or a connection to the
// node. Each is answered 404, not 500.
func clientAllocRPCNotFound(err error) bool {
	return structs.IsErrNoNodeConn(err) ||
		structs.IsErrUnknownAllocation(err) ||
		structs.IsErrUnknownNode(err)
}

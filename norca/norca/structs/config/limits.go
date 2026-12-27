// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"cmp"
	"fmt"
	"math"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
)

const (
	// LimitsNonStreamingConnsPerClient is the number of connections per
	// peer to reserve for non-streaming RPC connections. Since streaming
	// RPCs require their own TCP connection, they have their own limit
	// this amount lower than the overall limit. This reserves a number of
	// connections for Raft and other RPCs.
	//
	// TODO Remove limit once MultiplexV2 is used.
	LimitsNonStreamingConnsPerClient = 20

	// DefaultExecMaxFrameBytes is the default of exec_max_frame_bytes: 1 MiB
	// (Norca).
	DefaultExecMaxFrameBytes = 1 << 20

	// MinExecMaxFrameBytes is the smallest limit exec_max_frame_bytes takes
	// (Norca). The command line client sends the input of a session in
	// frames of up to 2754 bytes (2048 bytes of input, base64 in JSON); a
	// smaller limit would end its sessions at the first full read.
	MinExecMaxFrameBytes = 4096

	// The defaults of the parse_* limits, and the least memory that
	// parse_max_memory takes (Norca).
	DefaultParseMaxMemory      = "512MiB"
	DefaultParseMaxTime        = "10s"
	DefaultParseMaxConcurrent  = 4
	DefaultParseMaxRequestSize = "8MiB"
	MinParseMaxMemory          = 64 << 20
)

// Limits configures timeout limits similar to Consul's limits configuration
// parameters. Limits is the internal version with the fields parsed.
type Limits struct {
	// HTTPSHandshakeTimeout is the deadline by which HTTPS TLS handshakes
	// must complete.
	//
	// 0 means no timeout.
	HTTPSHandshakeTimeout string `hcl:"https_handshake_timeout"`

	// HTTPMaxConnsPerClient is the maximum number of concurrent HTTP
	// connections from a single IP address. nil/0 means no limit.
	//
	// An IPv6 client is counted by its /64. A connection that a handler
	// took over (the websocket of alloc exec) counts until it is closed.
	HTTPMaxConnsPerClient *int `hcl:"http_max_conns_per_client"`

	// RPCHandshakeTimeout is the deadline by which RPC handshakes must
	// complete. The RPC handshake includes the first byte read as well as
	// the TLS handshake and subsequent byte read if TLS is enabled.
	//
	// The deadline is reset after the first byte is read so when TLS is
	// enabled RPC connections may take (timeout * 2) to complete.
	//
	// The RPC handshake timeout only applies to servers. 0 means no
	// timeout.
	RPCHandshakeTimeout string `hcl:"rpc_handshake_timeout"`

	// RPCMaxConnsPerClient is the maximum number of concurrent RPC
	// connections from a single IP address. nil/0 means no limit.
	RPCMaxConnsPerClient *int `hcl:"rpc_max_conns_per_client"`

	// TokenReadRequestsPerSecond and TokenWriteRequestsPerSecond limit the
	// read (GET, HEAD) and the write requests of one ACL token on the HTTP
	// API of a server (Norca); requests without a known ACL token share one
	// limit. TokenReadBurst and TokenWriteBurst are the requests allowed at
	// once (default: the rate). nil/0 means no limit.
	TokenReadRequestsPerSecond  *int `hcl:"token_read_requests_per_second"`
	TokenReadBurst              *int `hcl:"token_read_burst"`
	TokenWriteRequestsPerSecond *int `hcl:"token_write_requests_per_second"`
	TokenWriteBurst             *int `hcl:"token_write_burst"`

	// ExecMaxFrameBytes is the largest input frame of an alloc exec session
	// that an agent reads from the client, in bytes (Norca): one message of
	// the websocket, which is a JSON object with the input in base64, so
	// about three quarters of it are input. A session that sends a larger
	// one is closed with the websocket status 1009 (message too big). The
	// frames are read before the exec RPC has checked the ACL token, so
	// this is what a client without a valid token can make the agent
	// buffer. The output of the task is not limited by it.
	//
	// nil means DefaultExecMaxFrameBytes, 0 means no limit. A value under
	// MinExecMaxFrameBytes is refused (ExecMaxFrame).
	ExecMaxFrameBytes *int `hcl:"exec_max_frame_bytes"`

	// An agent parses each job file and each file of external services that
	// a request brings in a process of its own (Norca). ParseMaxMemory is
	// the memory of such a process, ParseMaxTime its time,
	// ParseMaxConcurrent how many there are at a time, and
	// ParseMaxRequestSize the size of the request. There is no value for no
	// limit: a small file can ask for any amount (Parse).
	ParseMaxMemory      string `hcl:"parse_max_memory"`
	ParseMaxTime        string `hcl:"parse_max_time"`
	ParseMaxConcurrent  *int   `hcl:"parse_max_concurrent"`
	ParseMaxRequestSize string `hcl:"parse_max_request_size"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// ParseLimits are the parse_* limits, with their defaults.
type ParseLimits struct {
	Memory      int64 // in bytes
	Time        time.Duration
	Concurrent  int
	RequestSize int64 // in bytes
}

// Parse returns the parse_* limits, or an error for one that is not positive or
// is too small.
func (l *Limits) Parse() (ParseLimits, error) {
	var out ParseLimits

	memory, err := humanize.ParseBytes(cmp.Or(l.ParseMaxMemory, DefaultParseMaxMemory))
	if err != nil || memory < MinParseMaxMemory || memory > math.MaxInt64 {
		return out, fmt.Errorf("parse_max_memory must be a size of at least %s, not %q", humanize.IBytes(MinParseMaxMemory), l.ParseMaxMemory)
	}
	duration, err := time.ParseDuration(cmp.Or(l.ParseMaxTime, DefaultParseMaxTime))
	if err != nil || duration <= 0 {
		return out, fmt.Errorf("parse_max_time must be a duration above 0, not %q", l.ParseMaxTime)
	}
	concurrent := DefaultParseMaxConcurrent
	if l.ParseMaxConcurrent != nil {
		concurrent = *l.ParseMaxConcurrent
	}
	if concurrent <= 0 {
		return out, fmt.Errorf("parse_max_concurrent must be above 0, not %d", concurrent)
	}
	size, err := humanize.ParseBytes(cmp.Or(l.ParseMaxRequestSize, DefaultParseMaxRequestSize))
	if err != nil || size == 0 || size > math.MaxInt64 {
		return out, fmt.Errorf("parse_max_request_size must be a size above 0, not %q", l.ParseMaxRequestSize)
	}

	return ParseLimits{Memory: int64(memory), Time: duration, Concurrent: concurrent, RequestSize: int64(size)}, nil
}

// ExecMaxFrame returns the limit that exec_max_frame_bytes sets, in bytes;
// 0 is no limit. It returns an error for a value that is negative or under
// MinExecMaxFrameBytes.
func (l *Limits) ExecMaxFrame() (int64, error) {
	if l.ExecMaxFrameBytes == nil {
		return DefaultExecMaxFrameBytes, nil
	}
	switch v := *l.ExecMaxFrameBytes; {
	case v < 0:
		return 0, fmt.Errorf("exec_max_frame_bytes must be >= 0")
	case v > 0 && v < MinExecMaxFrameBytes:
		return 0, fmt.Errorf("exec_max_frame_bytes must be 0 (no limit) or at least %d", MinExecMaxFrameBytes)
	default:
		return int64(v), nil
	}
}

// DefaultLimits returns the default limits values. User settings should be
// merged into these defaults.
func DefaultLimits() Limits {
	return Limits{
		HTTPSHandshakeTimeout: "5s",
		HTTPMaxConnsPerClient: pointer.Of(100),
		RPCHandshakeTimeout:   "5s",
		RPCMaxConnsPerClient:  pointer.Of(100),
		ExecMaxFrameBytes:     pointer.Of(DefaultExecMaxFrameBytes),
		ParseMaxMemory:        DefaultParseMaxMemory,
		ParseMaxTime:          DefaultParseMaxTime,
		ParseMaxConcurrent:    pointer.Of(DefaultParseMaxConcurrent),
		ParseMaxRequestSize:   DefaultParseMaxRequestSize,
	}
}

// Merge returns a new Limits where non-empty/nil fields in the argument have
// precedence.
func (l *Limits) Merge(o Limits) Limits {
	m := *l

	if o.HTTPSHandshakeTimeout != "" {
		m.HTTPSHandshakeTimeout = o.HTTPSHandshakeTimeout
	}
	if o.HTTPMaxConnsPerClient != nil {
		m.HTTPMaxConnsPerClient = pointer.Of(*o.HTTPMaxConnsPerClient)
	}
	if o.RPCHandshakeTimeout != "" {
		m.RPCHandshakeTimeout = o.RPCHandshakeTimeout
	}
	if o.RPCMaxConnsPerClient != nil {
		m.RPCMaxConnsPerClient = pointer.Of(*o.RPCMaxConnsPerClient)
	}
	if o.TokenReadRequestsPerSecond != nil {
		m.TokenReadRequestsPerSecond = pointer.Of(*o.TokenReadRequestsPerSecond)
	}
	if o.TokenReadBurst != nil {
		m.TokenReadBurst = pointer.Of(*o.TokenReadBurst)
	}
	if o.TokenWriteRequestsPerSecond != nil {
		m.TokenWriteRequestsPerSecond = pointer.Of(*o.TokenWriteRequestsPerSecond)
	}
	if o.TokenWriteBurst != nil {
		m.TokenWriteBurst = pointer.Of(*o.TokenWriteBurst)
	}
	if o.ExecMaxFrameBytes != nil {
		m.ExecMaxFrameBytes = pointer.Of(*o.ExecMaxFrameBytes)
	}
	m.ParseMaxMemory = cmp.Or(o.ParseMaxMemory, m.ParseMaxMemory)
	m.ParseMaxTime = cmp.Or(o.ParseMaxTime, m.ParseMaxTime)
	if o.ParseMaxConcurrent != nil {
		m.ParseMaxConcurrent = pointer.Of(*o.ParseMaxConcurrent)
	}
	m.ParseMaxRequestSize = cmp.Or(o.ParseMaxRequestSize, m.ParseMaxRequestSize)

	return m
}

// Copy returns a new deep copy of a Limits struct.
func (l *Limits) Copy() Limits {
	c := *l
	if l.HTTPMaxConnsPerClient != nil {
		c.HTTPMaxConnsPerClient = pointer.Of(*l.HTTPMaxConnsPerClient)
	}
	if l.RPCMaxConnsPerClient != nil {
		c.RPCMaxConnsPerClient = pointer.Of(*l.RPCMaxConnsPerClient)
	}
	c.TokenReadRequestsPerSecond = pointer.Copy(l.TokenReadRequestsPerSecond)
	c.TokenReadBurst = pointer.Copy(l.TokenReadBurst)
	c.TokenWriteRequestsPerSecond = pointer.Copy(l.TokenWriteRequestsPerSecond)
	c.TokenWriteBurst = pointer.Copy(l.TokenWriteBurst)
	c.ExecMaxFrameBytes = pointer.Copy(l.ExecMaxFrameBytes)
	c.ParseMaxConcurrent = pointer.Copy(l.ParseMaxConcurrent)
	return c
}

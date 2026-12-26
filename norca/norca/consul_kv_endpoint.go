// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// consulKVMaxValueSize is the largest value of a key, as in Consul.
const consulKVMaxValueSize = 512 * 1024

// consulKVNoticeTimeout bounds the wait for the stream to store the notice
// of a change; the write has happened already.
const consulKVNoticeTimeout = 2 * time.Second

// ConsulKV is the RPC endpoint of the Consul KV kept in the bucket of the
// system bus (the KV backend "bus" of the Consul-compatible API of the
// clients). The clients have no access to the bucket: they forward the KV
// requests with the token of the request, and the servers apply the
// Variables rules of the path of the keys in the namespace of the request.
// The keys of every namespace and path are kept apart (ScopePrefix). The
// values are sealed with the keyring in the bucket (consul_kv_seal.go).
type ConsulKV struct {
	srv *Server
	ctx *RPCContext
}

func NewConsulKVEndpoint(srv *Server, ctx *RPCContext) *ConsulKV {
	return &ConsulKV{srv: srv, ctx: ctx}
}

// Get reads a key, or the keys with a prefix that the token may read. It
// blocks on the blocking index of the result like the other queries.
func (k *ConsulKV) Get(args *structs.ConsulKVGetRequest, reply *structs.ConsulKVGetResponse) error {
	authErr := k.srv.Authenticate(k.ctx, args)
	if done, err := k.srv.forward(structs.ConsulKVGetRPCMethod, args, args, reply); done {
		return err
	}
	metric := structs.RateMetricRead
	if args.Prefix {
		metric = structs.RateMetricList
	}
	k.srv.MeasureRPCRate("consul_kv", metric, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "consul_kv", "get"}, time.Now())

	if args.Key == "" && !args.Prefix {
		return consulKVBadRequest("Missing key name")
	}
	op := acl.VariablesCapabilityRead
	if args.Prefix {
		op = acl.VariablesCapabilityList
	}
	aclObj, path, err := k.authorize(args, args.RequestNamespace(), args.Path, op, args.Key)
	if err != nil {
		return err
	}
	kv, err := k.srv.consulKVHandle()
	if err != nil {
		return err
	}

	namespace := args.RequestNamespace()
	scope := consulkv.ScopePrefix(namespace, path)
	found, index, err := consulkv.Get(k.srv.shutdownCtx, kv, scope,
		args.Key, args.Prefix, args.MinQueryIndex, args.TimeToBlock())
	if err != nil {
		return consulKVError(err)
	}
	reply.Entries = make([]*structs.ConsulKVEntry, 0, len(found))
	for _, e := range found {
		// clean room bugfix: only the keys the token may read are listed.
		if !consulKVAllowed(aclObj, namespace, path, acl.VariablesCapabilityRead, e.Key) {
			continue
		}
		value, _, err := k.srv.encrypter.openConsulKV(scope+consulkv.EncodeKey(e.Key), e.Value)
		if err != nil {
			return fmt.Errorf("key %q: %w", e.Key, err)
		}
		reply.Entries = append(reply.Entries, &structs.ConsulKVEntry{Key: e.Key, Value: value, Revision: e.Revision})
	}
	reply.Index = index
	reply.KnownLeader = true
	return nil
}

// Put writes a key; with CAS set only when its revision is *CAS.
func (k *ConsulKV) Put(args *structs.ConsulKVPutRequest, reply *structs.ConsulKVWriteResponse) error {
	authErr := k.srv.Authenticate(k.ctx, args)
	if done, err := k.srv.forward(structs.ConsulKVPutRPCMethod, args, args, reply); done {
		return err
	}
	k.srv.MeasureRPCRate("consul_kv", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "consul_kv", "put"}, time.Now())

	if args.Key == "" {
		return consulKVBadRequest("Missing key name")
	}
	if len(args.Value) > consulKVMaxValueSize {
		return structs.NewErrRPCCoded(http.StatusRequestEntityTooLarge,
			fmt.Sprintf("Value exceeds %d byte limit", consulKVMaxValueSize))
	}
	_, path, err := k.authorize(args, args.RequestNamespace(), args.Path, acl.VariablesCapabilityWrite, args.Key)
	if err != nil {
		return err
	}
	kv, err := k.srv.consulKVHandle()
	if err != nil {
		return err
	}
	scope := consulkv.ScopePrefix(args.RequestNamespace(), path)
	sealed, err := k.srv.encrypter.sealConsulKV(scope+consulkv.EncodeKey(args.Key), args.Value)
	if err != nil {
		return fmt.Errorf("encrypting the value: %w", err)
	}
	revision, ok, err := consulkv.PutRevision(k.srv.shutdownCtx, kv, scope, args.Key, sealed, args.CAS)
	if err != nil {
		return consulKVError(err)
	}
	if ok {
		k.srv.consulKVNotify(args.RequestNamespace(), args.Key, bus.ConsulKVKeySet)
		k.srv.publishConsulKVEvent(structs.TypeConsulKVKeySet, args.RequestNamespace(), path, args.Key, revision)
	}
	reply.Ok = ok
	return nil
}

// Delete deletes a key; with CAS set only when its revision is *CAS. With
// Recurse it deletes the keys with the prefix one by one (not atomic): the
// token needs list on the prefix and destroy on every key it may read.
func (k *ConsulKV) Delete(args *structs.ConsulKVDeleteRequest, reply *structs.ConsulKVWriteResponse) error {
	authErr := k.srv.Authenticate(k.ctx, args)
	if done, err := k.srv.forward(structs.ConsulKVDeleteRPCMethod, args, args, reply); done {
		return err
	}
	k.srv.MeasureRPCRate("consul_kv", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "consul_kv", "delete"}, time.Now())

	if args.Key == "" && !args.Recurse {
		return consulKVBadRequest("Missing key name")
	}
	if args.CAS != nil && args.Recurse {
		return consulKVBadRequest("Conflicting flags: cas, recurse")
	}
	op := acl.VariablesCapabilityDestroy
	if args.Recurse {
		op = acl.VariablesCapabilityList
	}
	aclObj, path, err := k.authorize(args, args.RequestNamespace(), args.Path, op, args.Key)
	if err != nil {
		return err
	}
	kv, err := k.srv.consulKVHandle()
	if err != nil {
		return err
	}
	ctx := k.srv.shutdownCtx
	namespace := args.RequestNamespace()
	scope := consulkv.ScopePrefix(namespace, path)
	if !args.Recurse {
		ok, revision, err := consulkv.DeleteRevision(ctx, kv, scope, args.Key, args.CAS)
		if err != nil {
			return consulKVError(err)
		}
		// ok is the answer, also for a key that did not exist; the notice
		// and the event are for a key that was deleted.
		if revision != 0 {
			k.srv.consulKVNotify(namespace, args.Key, bus.ConsulKVKeyDeleted)
			k.srv.publishConsulKVEvent(structs.TypeConsulKVKeyDeleted, namespace, path, args.Key, revision)
		}
		reply.Ok = ok
		return nil
	}

	found, _, err := consulkv.Get(ctx, kv, scope, args.Key, true, 0, 0)
	if err != nil {
		return consulKVError(err)
	}
	for _, e := range found {
		if !consulKVAllowed(aclObj, namespace, path, acl.VariablesCapabilityRead, e.Key) {
			continue // not listed
		}
		// clean room bugfix: every key needs destroy.
		if !consulKVAllowed(aclObj, namespace, path, acl.VariablesCapabilityDestroy, e.Key) {
			return structs.ErrPermissionDenied
		}
		_, revision, err := consulkv.DeleteRevision(ctx, kv, scope, e.Key, nil)
		if err != nil {
			return consulKVError(err)
		}
		if revision != 0 {
			k.srv.consulKVNotify(namespace, e.Key, bus.ConsulKVKeyDeleted)
			k.srv.publishConsulKVEvent(structs.TypeConsulKVKeyDeleted, namespace, path, e.Key, revision)
		}
	}
	reply.Ok = true
	return nil
}

// consulKVNotify publishes the notice of a written or deleted key on the
// bus (Norca): the key without the value, stored in the stream
// NORCA_KV_CHANGES_<region>, so that a consumer learns that a setting
// changed, also after a disconnect. Best effort: a notice that can't be
// stored is logged; the write stands.
func (s *Server) consulKVNotify(namespace, key, typ string) {
	cfg := s.config.Bus
	if cfg == nil || !cfg.Events.Enabled {
		return
	}
	s.consulKV.l.Lock()
	nc := s.consulKV.nc
	s.consulKV.l.Unlock()
	if nc == nil {
		return
	}
	msg := bus.ConsulKVNotice(cfg.Events.SubjectPrefix, s.config.Region, namespace, key, typ, time.Now())
	js, err := jetstream.New(nc)
	if err == nil {
		ctx, cancel := context.WithTimeout(s.shutdownCtx, consulKVNoticeTimeout)
		_, err = js.PublishMsg(ctx, msg)
		cancel()
	}
	if err != nil {
		s.logger.Warn("system bus: the notice of a Consul KV change was not stored", "key", key, "error", err)
	}
}

// authorize resolves the ACL of the request and checks the Variables
// capability op on the path of key below the Variables path of the kv block
// (consul/kv by default), in the namespace of the request. It returns the
// ACL (nil: ACLs disabled) and the path.
//
// clean room bugfix: the clients have no access to the bucket of the Consul
// KV; this is where the Variables rules of the keys are enforced, with the
// token of the KV request (the anonymous policy without one). A node secret
// has no ACL and is denied.
func (k *ConsulKV) authorize(args structs.RequestWithIdentity, namespace, path, op, key string) (*acl.ACL, string, error) {
	path = strings.Trim(path, "/")
	if path == "" {
		path = consulkv.DefaultPath
	}
	aclObj, err := k.srv.ResolveACL(args)
	if err != nil {
		return nil, "", err
	}
	if !consulKVAllowed(aclObj, namespace, path, op, key) {
		return nil, "", structs.ErrPermissionDenied
	}
	return aclObj, path, nil
}

// consulKVAllowed reports whether aclObj (nil: ACLs disabled) has the
// Variables capability op on key.
func consulKVAllowed(aclObj *acl.ACL, namespace, path, op, key string) bool {
	return aclObj == nil || aclObj.AllowVariableOperation(namespace, consulkv.ACLPath(path, key), op, nil)
}

func consulKVBadRequest(msg string) error {
	return structs.NewErrRPCCoded(http.StatusBadRequest, msg)
}

// consulKVUnavailable is the error of a bucket that cannot be used now.
func consulKVUnavailable(err error) error {
	return structs.NewErrRPCCoded(http.StatusServiceUnavailable,
		"the Consul KV of the system bus is not available: "+err.Error())
}

// consulKVError maps the errors of the bus that a retry may resolve to
// 503, and a key that is too long to 400.
func consulKVError(err error) error {
	switch {
	case errors.Is(err, consulkv.ErrKeyTooLong):
		return consulKVBadRequest(err.Error())
	case errors.Is(err, nats.ErrNoResponders), errors.Is(err, nats.ErrTimeout),
		errors.Is(err, nats.ErrConnectionClosed), errors.Is(err, nats.ErrConnectionReconnecting),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		errors.Is(err, jetstream.ErrNoStreamResponse), errors.Is(err, jetstream.ErrStreamNotFound),
		errors.Is(err, jetstream.ErrBucketNotFound), errors.Is(err, jetstream.ErrJetStreamNotEnabled):
		return consulKVUnavailable(err)
	}
	// The bucket is full: its size limit keeps the other streams of the bus
	// their room. JetStream refuses the write (the bucket discards nothing).
	var apiErr *jetstream.APIError
	if errors.As(err, &apiErr) && strings.Contains(apiErr.Description, "maximum bytes exceeded") {
		return fmt.Errorf("the Consul KV of the system bus is full (bus.consul_kv_max_bytes): %w", err)
	}
	return err
}

// consulKVConn is the long-lived in-process connection of the ConsulKV
// endpoint to the bucket of the Consul KV. It reconnects by itself when the
// embedded NATS server restarts; one that is closed is replaced.
type consulKVConn struct {
	l  sync.Mutex
	nc *nats.Conn
	kv jetstream.KeyValue
}

// close closes the connection, on the shutdown of the bus.
func (c *consulKVConn) close() {
	c.l.Lock()
	defer c.l.Unlock()
	if c.nc != nil {
		c.nc.Close()
	}
	c.nc, c.kv = nil, nil
}

// consulKVHandle returns the bucket of the Consul KV for the ConsulKV
// endpoint, a coded 503 error when the server runs no bus or the bucket
// cannot be used yet.
func (s *Server) consulKVHandle() (jetstream.KeyValue, error) {
	if s.bus == nil {
		return nil, consulKVUnavailable(errors.New("the servers run no system bus"))
	}
	if !s.bus.JetStreamReady() {
		return nil, consulKVUnavailable(errors.New("the system bus has no JetStream meta leader"))
	}
	c := &s.consulKV
	c.l.Lock()
	defer c.l.Unlock()
	if c.nc != nil && c.nc.IsClosed() {
		// NATS closes a connection for good after some errors, and the client
		// does not connect again then.
		c.nc, c.kv = nil, nil
	}
	if c.kv != nil {
		return c.kv, nil
	}
	if c.nc == nil {
		nc, err := s.bus.Connect(nats.Name("norca-server-consul-kv"))
		if err != nil {
			return nil, consulKVUnavailable(err)
		}
		c.nc = nc
	}
	js, err := jetstream.New(c.nc)
	if err != nil {
		return nil, consulKVUnavailable(err)
	}
	ctx, cancel := context.WithTimeout(s.shutdownCtx, consulkv.Timeout)
	defer cancel()
	kv, err := js.KeyValue(ctx, bus.ConsulKVBucket)
	if err != nil {
		return nil, consulKVUnavailable(err)
	}
	c.kv = kv
	return kv, nil
}

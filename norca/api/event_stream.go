// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
)

const (
	TopicDeployment Topic = "Deployment"
	TopicEvaluation Topic = "Evaluation"
	TopicAllocation Topic = "Allocation"
	TopicJob        Topic = "Job"
	TopicNode       Topic = "Node"
	TopicNodePool   Topic = "NodePool"
	TopicQuota      Topic = "Quota"
	TopicService    Topic = "Service"
	TopicVariables  Topic = "Variables"
	TopicAll        Topic = "*"

	// TopicCSIVolume: VolumeAbnormal and VolumeRecovered, the changes of the
	// condition node plugins report for a volume (Norca).
	TopicCSIVolume Topic = "CSIVolume"
)

// ErrEventIndexGone is returned by StreamExact when the server can no longer
// deliver every event from the requested index on (it answered 410 Gone).
// The caller has to resynchronize: list the objects it watches again and
// resume streaming after the index of that listing, or after
// EventIndexGoneError.MissingIndex when that is higher.
var ErrEventIndexGone = errors.New("requested event index is no longer available")

// EventIndexGoneError is the error of StreamExact that wraps ErrEventIndexGone.
type EventIndexGoneError struct {
	// MissingIndex is the highest index at which events of the topics may be
	// missing; zero when the server did not name one. A listing made after this
	// error holds all changes up to it. The index of that listing can be lower, as
	// it is the one of the last change of what is listed, and streaming from there
	// would be refused again. On a busy server so can the index after this one, once
	// more events left the buffer. A stream without an index is not refused: open it
	// first, and list when it stands.
	MissingIndex uint64

	err error
}

func (e *EventIndexGoneError) Error() string {
	if e.err == nil {
		return ErrEventIndexGone.Error()
	}
	return fmt.Sprintf("%v: %v", ErrEventIndexGone, e.err)
}

func (e *EventIndexGoneError) Unwrap() []error { return []error{ErrEventIndexGone, e.err} }

// Events is a set of events for a corresponding index. Events returned for the
// index depend on which topics are subscribed to when a request is made.
type Events struct {
	Index  uint64
	Events []Event
	Err    error
}

// Topic is an event Topic
type Topic string

// String is a convenience function which returns the topic as a string type
// representation.
func (t Topic) String() string { return string(t) }

// Event holds information related to an event that occurred in Nomad.
// The Payload is a hydrated object related to the Topic
//
// The methods that return the object of the payload with its type, such as Job,
// read what the server sent: a change of Payload does not change what they
// return. An event that did not come from a server has only Payload, and they
// use that.
type Event struct {
	Topic      Topic
	Type       string
	Key        string
	Namespace  string
	FilterKeys []string
	Index      uint64
	Payload    map[string]interface{}

	// raw is the payload as the server sent it. The numbers of Payload are
	// float64 values except for objects, and cannot hold a time in nanoseconds.
	raw json.RawMessage
}

// UnmarshalJSON decodes an event. The payload of an object has json.Number for
// its numbers, as the objects that the client reads.
func (e *Event) UnmarshalJSON(data []byte) error {
	type plain Event // without this method
	aux := struct {
		*plain
		Payload json.RawMessage
	}{plain: (*plain)(e)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	e.Payload, e.raw = nil, aux.Payload
	if e.raw == nil {
		return nil
	}
	if e.Topic != TopicCustomObject {
		return json.Unmarshal(e.raw, &e.Payload)
	}
	payload, err := DecodeObjectValue(e.raw)
	if err != nil {
		return err
	}
	var ok bool
	if e.Payload, ok = payload.(map[string]any); !ok && payload != nil {
		return errors.New("the payload of the event is not an object")
	}
	return nil
}

// decodePayload decodes the payload into out, which has a field for each object
// of it, the way the answers of the other endpoints are decoded.
func (e *Event) decodePayload(out any) error {
	raw := e.raw
	if raw == nil {
		var err error
		if raw, err = json.Marshal(e.Payload); err != nil {
			return err
		}
	}
	return json.Unmarshal(raw, out)
}

// Deployment returns a Deployment struct from a given event payload. If the
// Event Topic is Deployment this will return a valid Deployment
func (e *Event) Deployment() (*Deployment, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, err
	}
	return out.Deployment, nil
}

// Evaluation returns a Evaluation struct from a given event payload. If the
// Event Topic is Evaluation this will return a valid Evaluation
func (e *Event) Evaluation() (*Evaluation, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, err
	}
	return out.Evaluation, nil
}

// Allocation returns a Allocation struct from a given event payload. If the
// Event Topic is Allocation this will return a valid Allocation.
func (e *Event) Allocation() (*Allocation, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, err
	}
	return out.Allocation, nil
}

// Job returns a Job struct from a given event payload. If the
// Event Topic is Job this will return a valid Job.
func (e *Event) Job() (*Job, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, err
	}
	return out.Job, nil
}

// Node returns a Node struct from a given event payload. If the
// Event Topic is Node this will return a valid Node.
func (e *Event) Node() (*Node, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, err
	}
	return out.Node, nil
}

// NodePool returns a NodePool struct from a given event payload. If the Event
// Topic is NodePool this will return a valid NodePool.
func (e *Event) NodePool() (*NodePool, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, err
	}
	return out.NodePool, nil
}

// Service returns a ServiceRegistration struct from a given event payload. If
// the Event Topic is Service this will return a valid ServiceRegistration.
func (e *Event) Service() (*ServiceRegistration, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, err
	}
	return out.Service, nil
}

// Variable returns the metadata of the changed variable from a given event
// payload. If the Event Topic is Variables this will return valid metadata.
// Variable events never carry the variable items.
func (e *Event) Variable() (*VariableMetadata, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, err
	}
	return out.Variable, nil
}

// QuotaSpec returns a QuotaSpec struct from a given event payload. If the
// Event Topic is Quota and the Type is QuotaSpecUpserted or QuotaSpecDeleted
// this will return a valid QuotaSpec.
func (e *Event) QuotaSpec() (*QuotaSpec, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, err
	}
	return out.QuotaSpec, nil
}

// QuotaUsage returns a QuotaUsage struct and the affected dimensions from a
// given event payload. If the Event Topic is Quota and the Type is
// QuotaExhausted or QuotaFreed this will return a valid QuotaUsage.
func (e *Event) QuotaUsage() (*QuotaUsage, []string, error) {
	var out eventPayload
	if err := e.decodePayload(&out); err != nil {
		return nil, nil, err
	}
	return out.QuotaUsage, out.Dimensions, nil
}

type eventPayload struct {
	Allocation *Allocation
	Deployment *Deployment
	Evaluation *Evaluation
	Job        *Job
	Node       *Node
	NodePool   *NodePool
	Service    *ServiceRegistration
	Variable   *VariableMetadata
	QuotaSpec  *QuotaSpec
	QuotaUsage *QuotaUsage
	Dimensions []string
}

// IsHeartbeat specifies if the event is an empty heartbeat used to
// keep a connection alive.
func (e *Events) IsHeartbeat() bool {
	return e.Index == 0 && len(e.Events) == 0
}

// EventStream is used to stream events from Nomad
type EventStream struct {
	client *Client
}

// EventStream returns a handle to the Events endpoint
func (c *Client) EventStream() *EventStream {
	return &EventStream{client: c}
}

// Stream establishes a new subscription to Nomad's event stream and streams
// results back to the returned channel.
func (e *EventStream) Stream(ctx context.Context, topics map[Topic][]string, index uint64, q *QueryOptions) (<-chan *Events, error) {
	return e.stream(ctx, topics, index, false, q)
}

// StreamExact is like Stream, but guarantees that every event with an index
// at or after index is delivered: to resume after the last processed event,
// pass its index plus one. If the server can no longer guarantee that, an
// error wrapping ErrEventIndexGone is returned and the caller has to
// resynchronize. The index must be positive.
//
// For topics whose keys are paths (Variables), keys may be glob patterns,
// for example "crd/example/Widget/*".
func (e *EventStream) StreamExact(ctx context.Context, topics map[Topic][]string, index uint64, q *QueryOptions) (<-chan *Events, error) {
	if index == 0 {
		return nil, errors.New("index must be positive for an exact event stream")
	}
	return e.stream(ctx, topics, index, true, q)
}

func (e *EventStream) stream(ctx context.Context, topics map[Topic][]string, index uint64, exact bool, q *QueryOptions) (<-chan *Events, error) {
	r, err := e.client.newRequest("GET", "/v1/event/stream")
	if err != nil {
		return nil, err
	}
	params := map[string]string{"index": strconv.FormatUint(index, 10)}
	if exact {
		params["exact"] = "true"
	}
	r.setQueryOptions(q.WithContext(ctx).withParams(params))

	// Build topic query params
	for topic, keys := range topics {
		// Without a parameter for it, the topic would be missing in the request,
		// and one without any topic asks for the events of all of them.
		if len(keys) == 0 {
			keys = []string{"*"}
		}
		for _, k := range keys {
			r.params.Add("topic", fmt.Sprintf("%s:%s", topic, k))
		}
	}

	_, resp, err := requireOK(e.client.doRequest(r))
	if err != nil {
		var respErr UnexpectedResponseError
		if errors.As(err, &respErr) && respErr.StatusCode() == http.StatusGone {
			return nil, &EventIndexGoneError{MissingIndex: respErr.index, err: err}
		}
		return nil, err
	}

	eventsCh := make(chan *Events, 10)
	go func() {
		defer resp.Body.Close()
		defer close(eventsCh)

		dec := json.NewDecoder(resp.Body)

		for ctx.Err() == nil {
			// Decode next newline delimited json of events
			var events Events
			if err := dec.Decode(&events); err != nil {
				// set error and fallthrough to
				// select eventsCh
				events = Events{Err: err}
			}
			if events.Err == nil && events.IsHeartbeat() {
				continue
			}

			select {
			case <-ctx.Done():
				return
			case eventsCh <- &events:
			}
			// A failed decode ends the stream: the body is broken or at its
			// end, and every later decode would fail the same way.
			if events.Err != nil {
				return
			}
		}
	}()

	return eventsCh, nil
}

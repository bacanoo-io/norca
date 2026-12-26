// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/mitchellh/mapstructure"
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
	// would be refused again.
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
type Event struct {
	Topic      Topic
	Type       string
	Key        string
	Namespace  string
	FilterKeys []string
	Index      uint64
	Payload    map[string]interface{}
}

// Deployment returns a Deployment struct from a given event payload. If the
// Event Topic is Deployment this will return a valid Deployment
func (e *Event) Deployment() (*Deployment, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, err
	}
	return out.Deployment, nil
}

// Evaluation returns a Evaluation struct from a given event payload. If the
// Event Topic is Evaluation this will return a valid Evaluation
func (e *Event) Evaluation() (*Evaluation, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, err
	}
	return out.Evaluation, nil
}

// Allocation returns a Allocation struct from a given event payload. If the
// Event Topic is Allocation this will return a valid Allocation.
func (e *Event) Allocation() (*Allocation, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, err
	}
	return out.Allocation, nil
}

// Job returns a Job struct from a given event payload. If the
// Event Topic is Job this will return a valid Job.
func (e *Event) Job() (*Job, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, err
	}
	return out.Job, nil
}

// Node returns a Node struct from a given event payload. If the
// Event Topic is Node this will return a valid Node.
func (e *Event) Node() (*Node, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, err
	}
	return out.Node, nil
}

// NodePool returns a NodePool struct from a given event payload. If the Event
// Topic is NodePool this will return a valid NodePool.
func (e *Event) NodePool() (*NodePool, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, err
	}
	return out.NodePool, nil
}

// Service returns a ServiceRegistration struct from a given event payload. If
// the Event Topic is Service this will return a valid ServiceRegistration.
func (e *Event) Service() (*ServiceRegistration, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, err
	}
	return out.Service, nil
}

// Variable returns the metadata of the changed variable from a given event
// payload. If the Event Topic is Variables this will return valid metadata.
// Variable events never carry the variable items.
func (e *Event) Variable() (*VariableMetadata, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, err
	}
	return out.Variable, nil
}

// QuotaSpec returns a QuotaSpec struct from a given event payload. If the
// Event Topic is Quota and the Type is QuotaSpecUpserted or QuotaSpecDeleted
// this will return a valid QuotaSpec.
func (e *Event) QuotaSpec() (*QuotaSpec, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, err
	}
	return out.QuotaSpec, nil
}

// QuotaUsage returns a QuotaUsage struct and the affected dimensions from a
// given event payload. If the Event Topic is Quota and the Type is
// QuotaExhausted or QuotaFreed this will return a valid QuotaUsage.
func (e *Event) QuotaUsage() (*QuotaUsage, []string, error) {
	out, err := e.decodePayload()
	if err != nil {
		return nil, nil, err
	}
	return out.QuotaUsage, out.Dimensions, nil
}

type eventPayload struct {
	Allocation *Allocation          `mapstructure:"Allocation"`
	Deployment *Deployment          `mapstructure:"Deployment"`
	Evaluation *Evaluation          `mapstructure:"Evaluation"`
	Job        *Job                 `mapstructure:"Job"`
	Node       *Node                `mapstructure:"Node"`
	NodePool   *NodePool            `mapstructure:"NodePool"`
	Service    *ServiceRegistration `mapstructure:"Service"`
	Variable   *VariableMetadata    `mapstructure:"Variable"`
	QuotaSpec  *QuotaSpec           `mapstructure:"QuotaSpec"`
	QuotaUsage *QuotaUsage          `mapstructure:"QuotaUsage"`
	Dimensions []string             `mapstructure:"Dimensions"`
}

func (e *Event) decodePayload() (*eventPayload, error) {
	var out eventPayload
	cfg := &mapstructure.DecoderConfig{
		Result: &out,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeHookFunc(time.RFC3339),
			base64ToBytesHookFunc(),
		),
	}

	dec, err := mapstructure.NewDecoder(cfg)
	if err != nil {
		return nil, err
	}

	if err := dec.Decode(e.Payload); err != nil {
		return nil, err
	}

	return &out, nil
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
	// WithContext copies the options but shares the Params map with the
	// caller: the parameters of the stream go into a copy of it.
	q = q.WithContext(ctx)
	if q.Params == nil {
		q.Params = map[string]string{}
	} else {
		q.Params = maps.Clone(q.Params)
	}
	q.Params["index"] = strconv.FormatUint(index, 10)
	if exact {
		q.Params["exact"] = "true"
	}
	r.setQueryOptions(q)

	// Build topic query params
	for topic, keys := range topics {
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

// base64ToBytesHookFunc decodes base64 strings into byte slices, the way
// encoding/json encodes []byte fields such as quota hashes.
func base64ToBytesHookFunc() mapstructure.DecodeHookFuncType {
	return func(f reflect.Type, t reflect.Type, data interface{}) (interface{}, error) {
		if f.Kind() != reflect.String || t != reflect.TypeOf([]byte(nil)) {
			return data, nil
		}
		return base64.StdEncoding.DecodeString(data.(string))
	}
}

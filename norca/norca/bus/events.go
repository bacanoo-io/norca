// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// The messages of the event stream: one per event of the event broker, on
// <prefix>.<region>.<namespace>.<topic> ("_" for events without a
// namespace), with the event JSON of the event stream API and the metadata
// in headers.

// Headers of the event messages. Nats-Msg-Id is the JetStream deduplication
// header; the others repeat the metadata of the event so that consumers can
// filter without decoding the payload.
const (
	HeaderMsgID     = "Nats-Msg-Id"
	HeaderRegion    = "Nomad-Region"
	HeaderIndex     = "Nomad-Index"
	HeaderTopic     = "Nomad-Topic"
	HeaderType      = "Nomad-Type"
	HeaderNamespace = "Nomad-Namespace"
	HeaderKey       = "Nomad-Key"

	// HeaderJob is the job of an event of the topics Job, Evaluation,
	// Allocation, Deployment and Service (Norca), so that a consumer filters
	// the events of its jobs without decoding the payload.
	HeaderJob = "Norca-Job"

	// HeaderRedacted is set ("true") on an event whose payload left out
	// parts that may hold secrets (Norca): the Job events.
	HeaderRedacted = "Norca-Redacted"

	// HeaderOmitted is set on an event whose payload the bus did not take
	// (Norca), to the reason: OmittedTooLarge or OmittedRefused.
	HeaderOmitted = "Norca-Omitted"
)

// The reasons of HeaderOmitted.
const (
	OmittedTooLarge = "too-large"
	OmittedRefused  = "refused"
)

// maxOmittedKey bounds the key of an event without its payload, in bytes: a
// message must not be refused for the size of its headers either.
const maxOmittedKey = 1024

const (
	// GapTopic and GapType mark a gap: events may be missing from the
	// stream from GapPayload.FromIndex up to the next event.
	GapTopic = "Bus"
	GapType  = "EventGap"

	// AdminSubjectToken is the token after the prefix of the admin events:
	// <prefix>.admin.<region>.<namespace>.<topic>. A region named "admin"
	// is refused (CheckSubjects).
	AdminSubjectToken = "admin"

	// AdminEventsShare and ConsulKVChangesShare are the parts of
	// bus.events.max_bytes the admin event stream and the stream of the
	// Consul KV notices may take: max_bytes divided by them. The event
	// stream takes the rest.
	AdminEventsShare     = 4
	ConsulKVChangesShare = 8

	// DefaultSubjectPrefix is the first part of the event subjects.
	DefaultSubjectPrefix = "norca"

	// ConsulKVBucket is the key-value bucket of the Consul KV of the
	// Consul-compatible API of the clients.
	ConsulKVBucket = "consul-kv"
)

// GapPayload is the payload of a gap marker.
type GapPayload struct {
	FromIndex uint64
	Reason    string
	Time      time.Time
}

// OmittedPayload is the payload of an event whose own payload the bus did not
// take.
type OmittedPayload struct {
	Reason string
	// Size is the size of the JSON of the event in bytes.
	Size int
}

// Event is an event of the broker to publish: its metadata and its JSON as
// the event stream API encodes it.
type Event struct {
	Index     uint64
	Topic     string
	Type      string
	Namespace string
	Key       string
	JSON      []byte

	// Admin is set for the events that only the holders of a right beyond
	// reading jobs may see (Norca): the ACL objects, node pools, nodes,
	// quotas, admission policies, admin network policies, the audit of the
	// secret store, the server roles and the backups. They go to the admin
	// event stream, on AdminEventSubject.
	Admin bool

	// Redacted is set when JSON left out parts of the event that may hold
	// secrets; the message gets the HeaderRedacted header.
	Redacted bool

	// Job is the job the event is about, empty for events of other
	// topics; the message gets the HeaderJob header.
	Job string

	// Unique tells apart events that share index, topic, type, namespace
	// and key (Norca): the audit records of the secret store are not
	// written to Raft and get the latest index, so two reads of one secret
	// would otherwise get one deduplication ID and the stream would drop
	// the second. Empty for the events of Raft changes.
	Unique string
}

// SubjectToken replaces the characters a subject token can't contain.
func SubjectToken(s string) string {
	return structs.BusSubjectToken(s)
}

// SubjectsCollide reports whether two subjects with wildcards match a common
// subject.
func SubjectsCollide(a, b string) bool {
	return natsserver.SubjectsCollide(a, b)
}

// SubjectIsSubsetMatch reports whether every subject the pattern subject
// matches is also matched by pattern.
func SubjectIsSubsetMatch(subject, pattern string) bool {
	st, pt := strings.Split(subject, "."), strings.Split(pattern, ".")
	for i, p := range pt {
		if p == ">" {
			return i < len(st)
		}
		if i >= len(st) || st[i] == ">" {
			return false
		}
		if p != "*" && st[i] != p {
			return false
		}
	}
	return len(st) == len(pt)
}

// SubjectIntersect returns the pattern that matches exactly the subjects
// both patterns match, and false when they have no subject in common.
func SubjectIntersect(a, b string) (string, bool) {
	at, bt := strings.Split(a, "."), strings.Split(b, ".")
	var out []string
	for i := 0; ; i++ {
		switch {
		case i == len(at) && i == len(bt):
			return strings.Join(out, "."), true
		case i < len(at) && at[i] == ">":
			if i == len(bt) {
				return "", false // ">" matches one token or more
			}
			return strings.Join(append(out, bt[i:]...), "."), true
		case i < len(bt) && bt[i] == ">":
			if i == len(at) {
				return "", false
			}
			return strings.Join(append(out, at[i:]...), "."), true
		case i == len(at) || i == len(bt):
			return "", false
		case at[i] == "*":
			out = append(out, bt[i])
		case bt[i] == "*" || at[i] == bt[i]:
			out = append(out, at[i])
		default:
			return "", false
		}
	}
}

// ChangeStreamSubjects are the subjects of the change streams of a region
// (change data capture): the events, the Consul KV notices and the admin
// events.
func ChangeStreamSubjects(prefix, region string) []string {
	return append(append(EventStreamSubjects(prefix, region), ConsulKVChangesSubjects(prefix, region)...),
		prefix+"."+AdminSubjectToken+"."+SubjectToken(region)+".>")
}

// ValidSubjectPrefix checks a subject prefix: tokens separated by dots.
func ValidSubjectPrefix(prefix string) error {
	for _, tok := range strings.Split(prefix, ".") {
		if tok == "" || strings.ContainsAny(tok, " *>\t\r\n") {
			return fmt.Errorf("invalid subject prefix %q", prefix)
		}
	}
	return nil
}

// EventSubject is the subject of the events of a topic of a namespace of a
// region. clean room bugfix: the namespace is a token of the subject, so
// a bus subscribe rule can be limited to the events of a namespace
// ("norca.*.dev.>"); events without a namespace use "_", which namespace
// names cannot contain.
func EventSubject(prefix, region, namespace, topic string) string {
	return prefix + "." + SubjectToken(region) + "." + SubjectToken(namespace) + "." + SubjectToken(topic)
}

// AdminEventSubject is the subject of an admin event (Event.Admin) of a
// topic of a namespace of a region.
func AdminEventSubject(prefix, region, namespace, topic string) string {
	return prefix + "." + AdminSubjectToken + "." + SubjectToken(region) + "." + SubjectToken(namespace) + "." + SubjectToken(topic)
}

// EventStreamName is the name of the event stream of a region.
func EventStreamName(region string) string {
	return regionStreamName("NORCA_EVENTS_", region)
}

// AdminEventStreamName is the name of the admin event stream of a region.
// Only the connections whose token may see every admin topic (a management
// token) reach it through the JetStream API.
func AdminEventStreamName(region string) string {
	return regionStreamName("NORCA_ADMIN_EVENTS_", region)
}

// TelemetryStreamName is the name of the stream of the task group usage
// reports of the clients of a region.
func TelemetryStreamName(region string) string {
	return regionStreamName("NORCA_TELEMETRY_", region)
}

// TelemetrySubjects are the subjects of the telemetry stream of a region: the
// usage reports of the nodes, norca.telemetry.<region>.<node>, and the values
// the servers publish for reported metrics,
// norca.telemetry.<region>.reported.<server>. The second has one token more,
// so the two never share a subject.
func TelemetrySubjects(region string) []string {
	token := SubjectToken(region)
	return []string{"norca.telemetry." + token + ".*", "norca.telemetry." + token + ".reported.*"}
}

// RiggerLogStreamName is the name of the stream of the logs of the
// operations of Rigger of a region.
func RiggerLogStreamName(region string) string {
	return regionStreamName("NORCA_RIGGER_LOGS_", region)
}

// regionStreamName is prefix followed by the region, with the characters a
// stream name can't contain replaced.
func regionStreamName(prefix, region string) string {
	return prefix + strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, region)
}

// EventMsgID is the deduplication ID of an event: the same event of a
// region gets the same ID however often it is published.
func EventMsgID(region string, ev *Event) string {
	id := fmt.Sprintf("%s:%d:%s:%s:%s:%s", region, ev.Index, ev.Topic, ev.Type, ev.Namespace, ev.Key)
	if ev.Unique != "" {
		id += ":" + ev.Unique
	}
	return id
}

// EventMessage builds the message of an event: its JSON with a "Region"
// field in front, and the metadata headers.
func EventMessage(prefix, region string, ev *Event) *nats.Msg {
	data := ev.JSON
	if len(data) > 0 && data[0] == '{' {
		data = withRegion(data, region)
	}
	subject := EventSubject(prefix, region, ev.Namespace, ev.Topic)
	if ev.Admin {
		subject = AdminEventSubject(prefix, region, ev.Namespace, ev.Topic)
	}
	msg := nats.NewMsg(subject)
	msg.Data = data
	msg.Header.Set(HeaderMsgID, EventMsgID(region, ev))
	msg.Header.Set(HeaderRegion, region)
	msg.Header.Set(HeaderIndex, strconv.FormatUint(ev.Index, 10))
	msg.Header.Set(HeaderTopic, ev.Topic)
	msg.Header.Set(HeaderType, ev.Type)
	if ev.Namespace != "" {
		msg.Header.Set(HeaderNamespace, ev.Namespace)
	}
	if ev.Key != "" {
		msg.Header.Set(HeaderKey, ev.Key)
	}
	if ev.Redacted {
		msg.Header.Set(HeaderRedacted, "true")
	}
	if ev.Job != "" {
		msg.Header.Set(HeaderJob, ev.Job)
	}
	return msg
}

// OmittedMessage builds the message that takes the place of an event that the bus
// refused: the event with its metadata, and in the place of its payload the
// reason and the size of the JSON. It is short whatever the event is.
func OmittedMessage(prefix, region string, ev *Event, reason string) *nats.Msg {
	short := *ev
	short.Key = shortKey(ev.Key)
	short.Job = shortKey(ev.Job)
	short.JSON, _ = json.Marshal(struct {
		Topic     string
		Type      string
		Key       string
		Namespace string
		Index     uint64
		Payload   map[string]OmittedPayload
	}{
		Topic:     ev.Topic,
		Type:      ev.Type,
		Key:       short.Key,
		Namespace: ev.Namespace,
		Index:     ev.Index,
		Payload:   map[string]OmittedPayload{"Omitted": {Reason: reason, Size: len(ev.JSON)}},
	})
	msg := EventMessage(prefix, region, &short)
	msg.Header.Set(HeaderOmitted, reason)
	return msg
}

// shortKey cuts a key that is too long and ends it with its hash, which keeps two
// of them apart.
func shortKey(key string) string {
	if len(key) <= maxOmittedKey {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return strings.ToValidUTF8(key[:maxOmittedKey], "") + "~" + hex.EncodeToString(sum[:8])
}

// withRegion adds a "Region" field to a JSON object, keeping the rest of it
// byte for byte.
func withRegion(raw []byte, region string) []byte {
	r, _ := json.Marshal(region)
	out := make([]byte, 0, len(raw)+len(r)+12)
	out = append(out, `{"Region":`...)
	out = append(out, r...)
	rest := raw[1:]
	if strings.TrimSpace(string(rest)) != "}" {
		out = append(out, ',')
	}
	return append(out, rest...)
}

// The Consul KV notices (Norca): when a key of the Consul KV of the bus is
// written or deleted through the Consul-compatible API, the leader
// publishes a notice without the value on
// <prefix>.<region>.<namespace>.ConsulKV.<type>, stored in the stream
// NORCA_KV_CHANGES_<region>. The event stream takes <prefix>.<region>.*.*,
// one token less, so the two streams do not share subjects and the resume
// of the event publisher (by Raft index) never meets a notice.
const (
	ConsulKVTopic      = "ConsulKV"
	ConsulKVKeySet     = "KeySet"
	ConsulKVKeyDeleted = "KeyDeleted"
)

// EventStreamSubjects are the subjects of the event stream of a region: the
// events and the gap markers, <prefix>.<region>.<namespace>.<topic>.
func EventStreamSubjects(prefix, region string) []string {
	return []string{prefix + "." + SubjectToken(region) + ".*.*"}
}

// ConsulKVChangesStreamName is the name of the stream of the Consul KV
// notices of a region.
func ConsulKVChangesStreamName(region string) string {
	return regionStreamName("NORCA_KV_CHANGES_", region)
}

// ConsulKVChangesSubjects are the subjects of the stream of the Consul KV
// notices of a region: <prefix>.<region>.<namespace>.ConsulKV.<type>.
func ConsulKVChangesSubjects(prefix, region string) []string {
	return []string{prefix + "." + SubjectToken(region) + ".*." + ConsulKVTopic + ".*"}
}

// ConsulKVNoticeSubject is the subject of a Consul KV notice.
func ConsulKVNoticeSubject(prefix, region, namespace, typ string) string {
	return EventSubject(prefix, region, namespace, ConsulKVTopic) + "." + SubjectToken(typ)
}

// ConsulKVNotice builds the notice of a written (ConsulKVKeySet) or deleted
// (ConsulKVKeyDeleted) key of the Consul KV: an event-shaped JSON with the
// key, never the value.
func ConsulKVNotice(prefix, region, namespace, key, typ string, now time.Time) *nats.Msg {
	ev := struct {
		Region    string
		Topic     string
		Type      string
		Key       string
		Namespace string
		Payload   map[string]any
	}{
		Region:    region,
		Topic:     ConsulKVTopic,
		Type:      typ,
		Key:       key,
		Namespace: namespace,
		Payload:   map[string]any{"ConsulKV": map[string]any{"Key": key, "Time": now.UTC()}},
	}
	data, _ := json.Marshal(ev)
	msg := nats.NewMsg(ConsulKVNoticeSubject(prefix, region, namespace, typ))
	msg.Data = data
	msg.Header.Set(HeaderRegion, region)
	msg.Header.Set(HeaderTopic, ConsulKVTopic)
	msg.Header.Set(HeaderType, typ)
	if namespace != "" {
		msg.Header.Set(HeaderNamespace, namespace)
	}
	msg.Header.Set(HeaderKey, key)
	return msg
}

// GapMessage builds a gap marker; its JSON has the shape of an event.
func GapMessage(prefix, region string, fromIndex uint64, reason string, now time.Time) *nats.Msg {
	ev := struct {
		Region    string
		Topic     string
		Type      string
		Key       string
		Namespace string
		Index     uint64
		Payload   map[string]GapPayload
	}{
		Region:  region,
		Topic:   GapTopic,
		Type:    GapType,
		Key:     region,
		Payload: map[string]GapPayload{"Gap": {FromIndex: fromIndex, Reason: reason, Time: now.UTC()}},
	}
	data, _ := json.Marshal(ev)
	msg := nats.NewMsg(EventSubject(prefix, region, "", GapTopic))
	msg.Data = data
	msg.Header.Set(HeaderMsgID, fmt.Sprintf("%s:gap:%d", region, fromIndex))
	msg.Header.Set(HeaderRegion, region)
	msg.Header.Set(HeaderTopic, GapTopic)
	msg.Header.Set(HeaderType, GapType)
	msg.Header.Set(HeaderKey, region)
	return msg
}

// storedLookBack is how many of the newest messages of the event stream are
// read to find the events of the newest index.
const storedLookBack = 2048

// LastEvents returns the Raft index of the newest event in a stream, by the
// Nomad-Index header of its last messages (gap markers have none), and the
// deduplication IDs of the events of that index that are in the stream. The
// events of one index are published as one batch, which can end half way:
// the publisher continues with that index and leaves these out. found is
// false for an empty stream or one without events.
func LastEvents(ctx context.Context, stream jetstream.Stream) (index uint64, ids map[string]bool, found bool, err error) {
	info, err := stream.Info(ctx)
	if err != nil {
		return 0, nil, false, err
	}
	ids = map[string]bool{}
	for seq := info.State.LastSeq; seq >= info.State.FirstSeq && seq > 0 && info.State.LastSeq-seq < storedLookBack; seq-- {
		msg, err := stream.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return 0, nil, false, err
		}
		v := msg.Header.Get(HeaderIndex)
		if v == "" {
			continue // a gap marker
		}
		idx, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			continue
		}
		if !found {
			index, found = idx, true
		}
		if idx != index {
			break // the index before: all of the newest one was read
		}
		ids[msg.Header.Get(HeaderMsgID)] = true
	}
	return index, ids, found, nil
}

// LastEventIndex returns the Raft index of the newest event in a stream.
func LastEventIndex(ctx context.Context, stream jetstream.Stream) (index uint64, found bool, err error) {
	index, _, found, err = LastEvents(ctx, stream)
	return index, found, err
}

// RiggerBundleBucket is the name of the object store of the bundles of
// Rigger of a region: letters, digits, dashes and underscores only.
func RiggerBundleBucket(region string) string {
	return "NORCA_RIGGER_BUNDLES_" + structs.BusAssetToken(region)
}

// RiggerLogSubjects are the subjects of the logs of the operations of
// Rigger of a region; RiggerLogSubject is the subject of one.
func RiggerLogSubjects(region string) string {
	return "norca.rigger.oplog." + SubjectToken(region) + ".*"
}

// RiggerLogSubject is the subject of the log of the operation id.
func RiggerLogSubject(region, id string) string {
	return "norca.rigger.oplog." + SubjectToken(region) + "." + SubjectToken(id)
}

// CheckSubjects checks that the subjects of the streams of a region do not
// overlap: the events on <prefix>.<region>.>, the admin events on
// <prefix>.admin.<region>.>, the usage reports on norca.telemetry.<region>.*
// and the reported values on norca.telemetry.<region>.reported.*, and the
// logs of the operations of Rigger on norca.rigger.oplog.<region>.*.
// JetStream refuses a stream whose subjects another stream has. With the
// default prefix a region named "telemetry", "admin" or "rigger" collides.
func CheckSubjects(prefix, region string) error {
	events := prefix + "." + SubjectToken(region) + ".>"
	admin := prefix + "." + AdminSubjectToken + "." + SubjectToken(region) + ".>"
	telemetry := TelemetrySubjects(region)
	riggerLogs := RiggerLogSubjects(region)
	if natsserver.SubjectsCollide(events, admin) {
		return fmt.Errorf("the events of region %q (%s) and its admin events (%s) would share subjects: "+
			"use another region name or another bus.events.subject_prefix", region, events, admin)
	}
	if natsserver.SubjectsCollide(events, riggerLogs) {
		return fmt.Errorf("the events of region %q (%s) and the logs of the Rigger operations (%s) would share subjects: "+
			"use another region name or another bus.events.subject_prefix", region, events, riggerLogs)
	}
	for _, other := range append([]string{riggerLogs}, telemetry...) {
		if natsserver.SubjectsCollide(admin, other) {
			return fmt.Errorf("the admin events of region %q (%s) and %s would share subjects: "+
				"use another bus.events.subject_prefix", region, admin, other)
		}
	}
	for _, other := range telemetry {
		if natsserver.SubjectsCollide(events, other) {
			return fmt.Errorf("the events of region %q (%s) and its usage reports (%s) would share subjects: "+
				"use another region name or another bus.events.subject_prefix", region, events, other)
		}
	}
	return nil
}

// StreamSettings are the limits of a stream the server manages.
type StreamSettings struct {
	Replicas   int
	MaxAge     time.Duration
	MaxBytes   int64
	MaxMsgSize int32
	Duplicates time.Duration

	// MaxMsgsPerSubject bounds the messages kept of one subject; 0 for no
	// bound. The oldest of the subject goes first.
	MaxMsgsPerSubject int64

	// Retention is the retention policy; the zero value is the limits
	// policy, under which no consumer removes a message for the others.
	Retention jetstream.RetentionPolicy

	// MaxConsumers bounds the consumers of the stream; 0 for no bound.
	MaxConsumers int

	// ConsumerLimits are the defaults and upper bounds of the inactive
	// threshold and the pending acknowledgements of the consumers.
	ConsumerLimits jetstream.StreamConsumerLimits
	Storage        jetstream.StorageType
	Compression    jetstream.StoreCompression

	// NoAck makes the stream store without acknowledging. It is set for a
	// stream whose subjects a connection without every right publishes to:
	// JetStream sends the acknowledgement to the reply subject the
	// publisher names, with its own rights, whatever the publisher may
	// publish itself.
	NoAck bool
}

// EnsureStream creates a stream or updates the settings of an existing one
// that differ. The storage type of an existing stream can't change and is
// kept.
func EnsureStream(ctx context.Context, js jetstream.JetStream, name, description string, subjects []string, set StreamSettings) error {
	apply := func(cfg *jetstream.StreamConfig) {
		cfg.Replicas = max(set.Replicas, 1)
		cfg.MaxAge = set.MaxAge
		cfg.MaxBytes = set.MaxBytes
		if cfg.MaxBytes <= 0 {
			cfg.MaxBytes = -1
		}
		cfg.MaxMsgSize = set.MaxMsgSize
		if cfg.MaxMsgSize <= 0 {
			cfg.MaxMsgSize = -1
		}
		cfg.Duplicates = set.Duplicates
		if set.MaxAge > 0 {
			// JetStream refuses a window longer than the messages are kept
			cfg.Duplicates = min(cfg.Duplicates, set.MaxAge)
		}
		cfg.MaxMsgsPerSubject = set.MaxMsgsPerSubject
		if cfg.MaxMsgsPerSubject <= 0 {
			cfg.MaxMsgsPerSubject = -1
		}
		cfg.Discard = jetstream.DiscardOld
		cfg.Retention = set.Retention
		cfg.MaxConsumers = set.MaxConsumers
		if cfg.MaxConsumers <= 0 {
			cfg.MaxConsumers = -1
		}
		cfg.ConsumerLimits = set.ConsumerLimits
		cfg.NoAck = set.NoAck
		if cfg.Storage == jetstream.FileStorage {
			cfg.Compression = set.Compression
		}
	}

	stream, err := js.Stream(ctx, name)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		cfg := jetstream.StreamConfig{
			Name:        name,
			Description: description,
			Subjects:    subjects,
			Storage:     set.Storage,
		}
		apply(&cfg)
		_, err = js.CreateStream(ctx, cfg)
		if errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
			return nil
		}
		return err
	}
	if err != nil {
		return err
	}
	cfg := stream.CachedInfo().Config
	before := cfg
	apply(&cfg)
	// The subjects follow too (Norca: the event stream narrowed to
	// <prefix>.<region>.*.* so that the Consul KV notices stay out of it).
	cfg.Subjects = slices.Clone(subjects)
	if cfg.Replicas == before.Replicas && cfg.MaxAge == before.MaxAge && cfg.MaxBytes == before.MaxBytes &&
		cfg.MaxMsgSize == before.MaxMsgSize && cfg.Duplicates == before.Duplicates &&
		cfg.MaxMsgsPerSubject == before.MaxMsgsPerSubject &&
		cfg.Discard == before.Discard && cfg.Compression == before.Compression &&
		cfg.Retention == before.Retention && cfg.MaxConsumers == before.MaxConsumers &&
		cfg.ConsumerLimits == before.ConsumerLimits && cfg.NoAck == before.NoAck &&
		slices.Equal(cfg.Subjects, before.Subjects) {
		return nil
	}
	_, err = js.UpdateStream(ctx, cfg)
	return err
}

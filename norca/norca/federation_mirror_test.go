// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// A stream in us follows the source of spec only when it mirrors the stream
// of that name in the domain of the source's region, through the durable of
// the pair ap to us on its delivery subject.
func TestFederationMirrorOK(t *testing.T) {
	ci.Parallel(t)

	spec := bus.FederationStreamSpec{
		Name:         bus.FederationCapacityStream("ap"),
		Subjects:     []string{bus.FederationCapacitySubject("ap")},
		SourceRegion: "ap",
	}
	durable := func(own string) *jetstream.StreamConsumerSource {
		return &jetstream.StreamConsumerSource{
			Name:           bus.FederationMirrorConsumer("ap", own),
			DeliverSubject: bus.FederationDeliverSubject("ap", own, spec.Name),
		}
	}
	// The server keeps the domain of a mirror as the API prefix nats.go made
	// of it.
	mirror := func(name, prefix string, consumer *jetstream.StreamConsumerSource) jetstream.StreamConfig {
		cfg := spec.MirrorConfig("us", 1)
		cfg.Mirror = &jetstream.StreamSource{Name: name, Consumer: consumer}
		if prefix != "" {
			cfg.Mirror.External = &jetstream.ExternalStream{APIPrefix: prefix}
		}
		return cfg
	}
	cases := []struct {
		name string
		cfg  jetstream.StreamConfig
		want bool
	}{
		{"mirror of the domain of the source through the durable of the pair", mirror(spec.Name, "$JS.fed-ap.API", durable("us")), true},
		{"mirror without a durable", mirror(spec.Name, "$JS.fed-ap.API", nil), false},
		{"mirror through the durable of another region", mirror(spec.Name, "$JS.fed-ap.API", durable("eu")), false},
		{"mirror through the durable of the pair on another delivery subject", mirror(spec.Name, "$JS.fed-ap.API",
			&jetstream.StreamConsumerSource{Name: bus.FederationMirrorConsumer("ap", "us"), DeliverSubject: "elsewhere"}), false},
		{"mirror of another domain", mirror(spec.Name, "$JS.fed-eu.API", durable("us")), false},
		{"mirror in the own domain", mirror(spec.Name, "", durable("us")), false},
		{"mirror of another stream", mirror(bus.FederationCapacityStream("us"), "$JS.fed-ap.API", durable("us")), false},
		{"source", spec.SourceConfig(1), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, federationMirrorOK(&jetstream.StreamInfo{Config: tc.cfg}, spec, "us"))
		})
	}
}

// The probe of a region opens the gate of its mirrors only when its capacity
// stream is found: not while the stream is not made yet, and not when nobody
// serves the region's domain. The server's own domain stands in for another
// region: its JetStream answers it like a region over the links.
func TestFederationProbeRegion(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)
	ctx := t.Context()

	// The domain answers, the stream is not made yet: closed.
	waitBus(t, func() (bool, error) {
		err := federationProbeRegion(ctx, js, "eu")
		return errors.Is(err, jetstream.ErrStreamNotFound), err
	})
	// Nobody serves the domain: closed.
	must.ErrorIs(t, federationProbeRegion(ctx, js, "zz"), nats.ErrNoResponders)

	// The stream is found: open.
	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	must.NoError(t, federationProbeRegion(ctx, js, "eu"))
}

// A read gets no answer from JetStream when nobody answers (no responders, a
// timeout) and when the account's JetStream answers "not enabled" (10039),
// which is what a link answers for a domain the region does not import. Any
// other answer of the API is an answer.
func TestFederationNoAnswer(t *testing.T) {
	ci.Parallel(t)

	api := func(code jetstream.ErrorCode) error {
		return fmt.Errorf("reading: %w", &jetstream.APIError{Code: 503, ErrorCode: code})
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"no responders", nats.ErrNoResponders, true},
		{"wrapped no responders", fmt.Errorf("reading: %w", nats.ErrNoResponders), true},
		{"deadline", context.DeadlineExceeded, true},
		{"timeout", nats.ErrTimeout, true},
		{"not enabled", api(jetstream.JSErrCodeJetStreamNotEnabledForAccount), true},
		{"stream not found", jetstream.ErrStreamNotFound, false},
		{"another API error", api(10077), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, federationNoAnswer(tc.err))
		})
	}
}

// The probe never opens the gate for a region that answers "not enabled".
func TestFederationProbeRegion_NotEnabledIsClosed(t *testing.T) {
	ci.Parallel(t)

	notEnabled := fmt.Errorf("reading: %w", &jetstream.APIError{Code: 503, ErrorCode: jetstream.JSErrCodeJetStreamNotEnabledForAccount})
	must.Error(t, federationProbeOutcome(notEnabled))
	must.Error(t, federationProbeOutcome(fmt.Errorf("reading: %w", jetstream.ErrStreamNotFound)))
	must.Error(t, federationProbeOutcome(nats.ErrNoResponders))
	must.Error(t, federationProbeOutcome(nats.ErrConnectionClosed))
	must.NoError(t, federationProbeOutcome(nil))
	must.NoError(t, federationProbeOutcome(&jetstream.APIError{Code: 400, ErrorCode: 10077}))
}

// A reset waits for a later pass only when the source is not ready: a missing
// durable or stream, JetStream not enabled, or no answer. A deterministic
// failure is returned, so it is not hidden at debug level for ever.
func TestFederationDurableNotReady(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"consumer not found", fmt.Errorf("r: %w", jetstream.ErrConsumerNotFound), true},
		{"stream not found", fmt.Errorf("r: %w", jetstream.ErrStreamNotFound), true},
		{"not enabled", fmt.Errorf("r: %w", jetstream.ErrJetStreamNotEnabledForAccount), true},
		{"no responders", fmt.Errorf("r: %w", nats.ErrNoResponders), true},
		{"timeout", fmt.Errorf("r: %w", nats.ErrTimeout), true},
		{"deadline", fmt.Errorf("r: %w", context.DeadlineExceeded), true},
		{"empty reset response", fmt.Errorf("r: %w", jetstream.ErrConsumerResetResponseEmpty), false},
		{"invalid name", fmt.Errorf("r: %w", jetstream.ErrInvalidConsumerName), false},
		{"json", fmt.Errorf("r: %w", &json.SyntaxError{}), false},
		{"closed connection", fmt.Errorf("r: %w", nats.ErrConnectionClosed), false},
		{"another API error", fmt.Errorf("r: %w", &jetstream.APIError{Code: 500, ErrorCode: 10077}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, federationDurableNotReady(tc.err))
		})
	}
}

// federationStreamNames lists the streams of the account FEDERATION, sorted.
func federationStreamNames(ctx context.Context, js jetstream.JetStream) ([]string, error) {
	var names []string
	lister := js.StreamNames(ctx)
	for name := range lister.Name() {
		names = append(names, name)
	}
	if err := lister.Err(); err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// checkFederationStreams checks that the account FEDERATION of the server
// holds exactly the streams of the federation {origin, regions}: the sources
// of its own region, and a mirror of every other stream that follows the
// domain of its source, with MirrorDirect off and the replicas of a
// standalone bus.
func checkFederationStreams(ctx context.Context, s *Server, js jetstream.JetStream, origin string, regions []string) error {
	region := s.config.Region
	var want []string
	for _, spec := range bus.FederationStreamSpecs(origin, regions) {
		want = append(want, spec.Name)
		stream, err := js.Stream(ctx, spec.Name)
		if err != nil {
			return fmt.Errorf("%s: stream %s: %w", region, spec.Name, err)
		}
		cfg := stream.CachedInfo().Config
		if spec.SourceRegion == region {
			if cfg.Mirror != nil {
				return fmt.Errorf("%s: %s is a mirror, want the source", region, spec.Name)
			}
			continue
		}
		prefix := "$JS." + bus.FederationDomain(spec.SourceRegion) + ".API"
		m := cfg.Mirror
		if m == nil || m.Name != spec.Name || m.External == nil || m.External.APIPrefix != prefix {
			return fmt.Errorf("%s: %s is not a mirror of %s in %s: %+v", region, spec.Name, spec.Name, prefix, m)
		}
		if cfg.MirrorDirect || len(cfg.Subjects) > 0 || cfg.Replicas != 1 {
			return fmt.Errorf("%s: mirror %s: mirror direct %v, subjects %v, replicas %d",
				region, spec.Name, cfg.MirrorDirect, cfg.Subjects, cfg.Replicas)
		}
	}
	got, err := federationStreamNames(ctx, js)
	if err != nil {
		return fmt.Errorf("%s: listing the streams: %w", region, err)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("%s: streams %v, want %v", region, got, want)
	}
	return nil
}

// mirrorEqualsSource checks that the mirror of stream dst sees holds what its
// source in src holds: the same last sequence; at every sequence from the
// source's first to its last the same subject and data, or no message in
// both (a deleted message, or the marker of a skip, is not found); and no
// message below the source's first sequence, where the source holds none.
func mirrorEqualsSource(ctx context.Context, src, dst jetstream.JetStream, stream string) error {
	source, err := src.Stream(ctx, stream)
	if err != nil {
		return fmt.Errorf("source %s: %w", stream, err)
	}
	mirror, err := dst.Stream(ctx, stream)
	if err != nil {
		return fmt.Errorf("mirror %s: %w", stream, err)
	}
	sinfo, err := source.Info(ctx)
	if err != nil {
		return fmt.Errorf("source %s: %w", stream, err)
	}
	minfo, err := mirror.Info(ctx)
	if err != nil {
		return fmt.Errorf("mirror %s: %w", stream, err)
	}
	first, last := sinfo.State.FirstSeq, sinfo.State.LastSeq
	if minfo.State.LastSeq != last {
		return fmt.Errorf("mirror %s has the last sequence %d, the source %d", stream, minfo.State.LastSeq, last)
	}
	for seq := minfo.State.FirstSeq; seq > 0 && seq < first; seq++ {
		if _, err := mirror.GetMsg(ctx, seq); !errors.Is(err, jetstream.ErrMsgNotFound) {
			return fmt.Errorf("mirror %s holds the sequence %d below the first %d of the source: %v", stream, seq, first, err)
		}
	}
	for seq := max(first, 1); seq <= last; seq++ {
		want, werr := source.GetMsg(ctx, seq)
		if werr != nil && !errors.Is(werr, jetstream.ErrMsgNotFound) {
			return fmt.Errorf("source %s sequence %d: %w", stream, seq, werr)
		}
		got, gerr := mirror.GetMsg(ctx, seq)
		if gerr != nil && !errors.Is(gerr, jetstream.ErrMsgNotFound) {
			return fmt.Errorf("mirror %s sequence %d: %w", stream, seq, gerr)
		}
		switch {
		case werr != nil && gerr != nil:
		case werr != nil || gerr != nil:
			return fmt.Errorf("%s sequence %d: in the source %v, in the mirror %v", stream, seq, werr == nil, gerr == nil)
		case want.Subject != got.Subject || !bytes.Equal(want.Data, got.Data):
			return fmt.Errorf("%s sequence %d: the mirror holds %s %q, the source %s %q",
				stream, seq, got.Subject, got.Data, want.Subject, want.Data)
		}
	}
	return nil
}

// waitFederationStreams waits until every server holds the streams of the
// federation {origin, regions} (checkFederationStreams).
func waitFederationStreams(t *testing.T, servers map[string]*Server, js map[string]jetstream.JetStream, origin string, regions []string) {
	t.Helper()
	waitFederation(t, func() error {
		for _, region := range slices.Sorted(maps.Keys(servers)) {
			if err := checkFederationStreams(t.Context(), servers[region], js[region], origin, regions); err != nil {
				return err
			}
		}
		return nil
	})
}

// federationJSByRegion opens a JetStream connection into the account
// FEDERATION of every server.
func federationJSByRegion(t *testing.T, servers map[string]*Server) map[string]jetstream.JetStream {
	t.Helper()
	out := make(map[string]jetstream.JetStream, len(servers))
	for region, s := range servers {
		out[region] = federationJS(t, s)
	}
	return out
}

// putFederationPointer writes the pointer to the key current of fed-config.
func putFederationPointer(t *testing.T, js jetstream.JetStream, p structs.FederationPointer) []byte {
	t.Helper()
	raw, err := json.Marshal(p)
	must.NoError(t, err)
	kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
	must.NoError(t, err)
	_, err = kv.Put(t.Context(), structs.FederationCurrentKey, raw)
	must.NoError(t, err)
	return raw
}

// readFederationPointer reads the key current of the copy of fed-config js
// sees.
func readFederationPointer(ctx context.Context, js jetstream.JetStream) ([]byte, error) {
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	if err != nil {
		return nil, err
	}
	entry, err := kv.Get(ctx, structs.FederationCurrentKey)
	if err != nil {
		return nil, err
	}
	return entry.Value(), nil
}

// readFederationObject reads an object of the copy of fed-packages js sees.
func readFederationObject(ctx context.Context, js jetstream.JetStream, name string) ([]byte, error) {
	obs, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	if err != nil {
		return nil, err
	}
	return obs.GetBytes(ctx, name)
}

// listFederationObjects lists the names of the objects of the copy of
// fed-packages js sees, sorted.
func listFederationObjects(ctx context.Context, js jetstream.JetStream) ([]string, error) {
	obs, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	if err != nil {
		return nil, err
	}
	infos, err := obs.List(ctx)
	if errors.Is(err, jetstream.ErrNoObjectsFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		names = append(names, info.Name)
	}
	slices.Sort(names)
	return names, nil
}

// federationStreamState returns the state and the creation time of a stream.
func federationStreamState(ctx context.Context, js jetstream.JetStream, name string) (jetstream.StreamState, time.Time, error) {
	stream, err := js.Stream(ctx, name)
	if err != nil {
		return jetstream.StreamState{}, time.Time{}, err
	}
	info := stream.CachedInfo()
	return info.State, info.Created, nil
}

// The leader of every region keeps the mirrors of the configured list: the
// spokes mirror the packages and the config of the origin, every region the
// capacity and registry streams of the others. A pointer and a large object
// put in the origin read back in the spokes, and the leader of a spoke prunes
// its mirror to the newest ten objects.
func TestFederation_MirrorsFollow(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)

	// Every mirror in the spokes, the registries included, follows the
	// durable of its pair on the source.
	for _, region := range []string{"us", "ap"} {
		for _, spec := range bus.FederationStreamSpecs("eu", regions) {
			if spec.SourceRegion == region {
				continue
			}
			stream, err := js[region].Stream(ctx, spec.Name)
			must.NoError(t, err)
			m := stream.CachedInfo().Config.Mirror
			must.NotNil(t, m, must.Sprintf("%s in %s", spec.Name, region))
			must.NotNil(t, m.Consumer, must.Sprintf("%s in %s", spec.Name, region))
			must.Eq(t, bus.FederationMirrorConsumer(spec.SourceRegion, region), m.Consumer.Name,
				must.Sprintf("%s in %s", spec.Name, region))
		}
	}

	// A pointer and its object of 300 KiB, put in the origin.
	payload := bytes.Repeat([]byte("0123456789abcdef"), 300<<10/16)
	first := structs.FederationObjectName(1, 1, pruneDigest("a"))
	obs, err := js["eu"].ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	_, err = obs.PutBytes(ctx, first, payload)
	must.NoError(t, err)
	pointer := putFederationPointer(t, js["eu"], structs.FederationPointer{
		Epoch: 1, Version: 1, Digest: pruneDigest("a"), Object: first,
	})
	for _, region := range []string{"us", "ap"} {
		waitFederation(t, func() error {
			got, err := readFederationPointer(ctx, js[region])
			if err != nil {
				return fmt.Errorf("%s: pointer: %w", region, err)
			}
			if !bytes.Equal(pointer, got) {
				return fmt.Errorf("%s: pointer %s, want %s", region, got, pointer)
			}
			object, err := readFederationObject(ctx, js[region], first)
			if err != nil {
				return fmt.Errorf("%s: object %s: %w", region, first, err)
			}
			if !bytes.Equal(payload, object) {
				return fmt.Errorf("%s: object %s has %d bytes, want %d", region, first, len(object), len(payload))
			}
			return nil
		})
	}

	// Twelve more versions, and the pointer to the newest: each spoke's
	// leader prunes its mirror to the newest ten.
	var kept []string
	for v := uint64(2); v <= 13; v++ {
		name := structs.FederationObjectName(1, v, pruneDigest("a"))
		_, err := obs.PutBytes(ctx, name, []byte("package"))
		must.NoError(t, err)
		if v >= 4 {
			kept = append(kept, name)
		}
	}
	slices.Sort(kept)
	putFederationPointer(t, js["eu"], structs.FederationPointer{
		Epoch: 1, Version: 13, Digest: pruneDigest("a"), Object: structs.FederationObjectName(1, 13, pruneDigest("a")),
	})
	for _, region := range []string{"us", "ap"} {
		waitFederation(t, func() error {
			got, err := listFederationObjects(ctx, js[region])
			if err != nil {
				return fmt.Errorf("%s: listing the objects: %w", region, err)
			}
			if !slices.Equal(kept, got) {
				return fmt.Errorf("%s: objects %v, want %v", region, got, kept)
			}
			return nil
		})
	}
}

// A message on the capacity subject of a spoke reaches the mirror of its
// capacity stream in the other spoke, through the hub, and in the hub.
func TestFederation_SpokeToSpokeMirror(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)

	ack, err := js["ap"].Publish(ctx, bus.FederationCapacitySubject("ap"), []byte("capacity of ap"))
	must.NoError(t, err)
	for _, region := range []string{"us", "eu"} {
		waitFederation(t, func() error {
			stream, err := js[region].Stream(ctx, bus.FederationCapacityStream("ap"))
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			msg, err := stream.GetLastMsgForSubject(ctx, bus.FederationCapacitySubject("ap"))
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			if string(msg.Data) != "capacity of ap" || msg.Sequence != ack.Sequence {
				return fmt.Errorf("%s: message %d %q, want %d", region, msg.Sequence, msg.Data, ack.Sequence)
			}
			return nil
		})
	}
}

// federationStreamMark is what shows that a stream was neither made again nor
// changed: its creation time, last sequence and generation.
type federationStreamMark struct {
	Created    time.Time
	LastSeq    uint64
	Generation string
}

// federationStreamMarks reads the marks of the streams named.
func federationStreamMarks(ctx context.Context, js jetstream.JetStream, names []string) (map[string]federationStreamMark, error) {
	marks := make(map[string]federationStreamMark, len(names))
	for _, name := range names {
		stream, err := js.Stream(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		info := stream.CachedInfo()
		marks[name] = federationStreamMark{
			Created:    info.Created,
			LastSeq:    info.State.LastSeq,
			Generation: info.Config.Metadata[bus.MetaFederationGeneration],
		}
	}
	return marks, nil
}

// A region that is down keeps its mirrors in the others: passes of the
// reconcile in eu and us after the server of ap stopped leave the mirrors of
// ap's capacity and registry as they are, with their sequences. ap restarts
// on its store, finds its sources untouched, and its next report reaches the
// same mirrors.
func TestFederation_RegionDownKeepsMirrors(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	p := newFederationPKI(t)
	servers := startFederationRegionsPKI(t, p, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)

	apStreams := []string{bus.FederationCapacityStream("ap"), bus.FederationRegistryStream("ap")}
	for _, subject := range []string{bus.FederationCapacitySubject("ap"), bus.FederationRegistrySubject("ap")} {
		_, err := js["ap"].Publish(ctx, subject, []byte("report of ap"))
		must.NoError(t, err)
	}
	followers := []string{"eu", "us"}
	waitFederation(t, func() error {
		for _, region := range followers {
			marks, err := federationStreamMarks(ctx, js[region], apStreams)
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			for name, m := range marks {
				if m.LastSeq != 1 {
					return fmt.Errorf("%s: %s has last sequence %d, want 1", region, name, m.LastSeq)
				}
			}
		}
		return nil
	})
	mirrors := map[string]map[string]federationStreamMark{}
	for _, region := range followers {
		marks, err := federationStreamMarks(ctx, js[region], apStreams)
		must.NoError(t, err)
		mirrors[region] = marks
	}
	sources, err := federationStreamMarks(ctx, js["ap"], apStreams)
	must.NoError(t, err)

	ap := servers["ap"]
	store := ap.config.Bus.StoreDir
	must.NoError(t, ap.Shutdown())

	for _, region := range followers {
		waitFederationPasses(t, servers[region], 3)
	}
	for _, region := range followers {
		marks, err := federationStreamMarks(ctx, js[region], apStreams)
		must.NoError(t, err, must.Sprintf("%s lost a mirror of ap", region))
		must.Eq(t, mirrors[region], marks, must.Sprintf("the mirrors of ap in %s", region))
	}

	// ap comes back on its store.
	fed := &config.FederationConfig{Origin: "eu", Regions: regions}
	back := startFederationServer(t, p, "ap", fed, func(c *Config) { c.Bus.StoreDir = store })
	TestJoin(t, servers["eu"], back)
	backJS := federationJS(t, back)
	var marks map[string]federationStreamMark
	waitBus(t, func() (bool, error) {
		marks, err = federationStreamMarks(ctx, backJS, apStreams)
		return err == nil, err
	})
	must.Eq(t, sources, marks, must.Sprint("the sources of ap after its restart"))

	ack, err := backJS.Publish(ctx, bus.FederationCapacitySubject("ap"), []byte("ap is back"))
	must.NoError(t, err)
	must.Eq(t, uint64(2), ack.Sequence)
	waitFederation(t, func() error {
		for _, region := range followers {
			marks, err := federationStreamMarks(ctx, js[region], apStreams[:1])
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			m := marks[apStreams[0]]
			if m.LastSeq != 2 || !m.Created.Equal(mirrors[region][apStreams[0]].Created) {
				return fmt.Errorf("%s: %s %+v, want last sequence 2 in the same mirror", region, apStreams[0], m)
			}
		}
		return nil
	})
}

// putFederationHistory puts the history keys of the versions from to to, all
// of epoch 1 and each with a history entry, to fed-config through js. Each key
// is its own subject, so the bucket keeps every one.
func putFederationHistory(t *testing.T, js jetstream.JetStream, from, to uint64) {
	t.Helper()
	kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
	must.NoError(t, err)
	for v := from; v <= to; v++ {
		_, err := kv.Put(t.Context(), structs.FederationHistoryKey(1, v), historyEntry(t))
		must.NoError(t, err)
	}
}

// waitMirrorEqualsSource waits until the mirror of every stream named that dst
// sees holds what its source in src holds (mirrorEqualsSource).
func waitMirrorEqualsSource(t *testing.T, src, dst jetstream.JetStream, streams ...string) {
	t.Helper()
	waitFederation(t, func() error {
		for _, stream := range streams {
			if err := mirrorEqualsSource(t.Context(), src, dst, stream); err != nil {
				return err
			}
		}
		return nil
	})
}

// federationDurableInfo reads the info of the durable name on stream.
func federationDurableInfo(ctx context.Context, js jetstream.JetStream, stream, name string) (*jetstream.ConsumerInfo, error) {
	consumer, err := js.PushConsumer(ctx, stream, name)
	if err != nil {
		return nil, fmt.Errorf("durable %s on %s: %w", name, stream, err)
	}
	return consumer.CachedInfo(), nil
}

// waitFederationDurableOwned waits until the durable of want on stream has the
// configuration of the source again (FederationDurableDiff).
func waitFederationDurableOwned(t *testing.T, js jetstream.JetStream, stream string, want jetstream.ConsumerConfig) {
	t.Helper()
	waitFederation(t, func() error {
		info, err := federationDurableInfo(t.Context(), js, stream, want.Durable)
		if err != nil {
			return err
		}
		if diff := bus.FederationDurableDiff(info.Config, want); len(diff) > 0 {
			return fmt.Errorf("durable %s on %s differs in %v", want.Durable, stream, diff)
		}
		return nil
	})
}

// replaceFederationDurable deletes the durable cfg.Durable on stream and makes
// it with cfg, as an operator would by hand. It tries again while the
// reconcile of the source makes the durable in between, and returns the info
// of the durable made by hand.
func replaceFederationDurable(t *testing.T, js jetstream.JetStream, stream string, cfg jetstream.ConsumerConfig) *jetstream.ConsumerInfo {
	t.Helper()
	ctx := t.Context()
	var info *jetstream.ConsumerInfo
	waitFederation(t, func() error {
		if err := js.DeleteConsumer(ctx, stream, cfg.Durable); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
			return fmt.Errorf("deleting the durable %s on %s: %w", cfg.Durable, stream, err)
		}
		consumer, err := js.CreatePushConsumer(ctx, stream, cfg)
		if err != nil {
			return fmt.Errorf("making the durable %s on %s: %w", cfg.Durable, stream, err)
		}
		info = consumer.CachedInfo()
		return nil
	})
	return info
}

// A mirror deleted by hand in a spoke, once caught up, and made again by the
// reconcile holds every message of its source. The durable of the pair has
// taken the old mirror's acks up to the source's last sequence; a new mirror
// that started from there would hold none of the messages before it. The
// reset of the durable to the first sequence before the mirror is made hands
// the new mirror every message again.
func TestFederation_MirrorRemadeHoldsAll(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	stream := bus.FederationConfigStream
	durable := bus.FederationMirrorConsumer("eu", "us")

	putFederationHistory(t, js["eu"], 1, 5)
	waitMirrorEqualsSource(t, js["eu"], js["us"], stream)
	waitFederation(t, func() error {
		state, _, err := federationStreamState(ctx, js["eu"], stream)
		if err != nil {
			return err
		}
		info, err := federationDurableInfo(ctx, js["eu"], stream, durable)
		if err != nil {
			return err
		}
		if info.AckFloor.Stream != state.LastSeq {
			return fmt.Errorf("durable %s has the ack floor %d, the source the last sequence %d",
				durable, info.AckFloor.Stream, state.LastSeq)
		}
		return nil
	})
	_, created, err := federationStreamState(ctx, js["us"], stream)
	must.NoError(t, err)

	must.NoError(t, js["us"].DeleteStream(ctx, stream))
	waitFederation(t, func() error {
		_, remade, err := federationStreamState(ctx, js["us"], stream)
		if err != nil {
			return err
		}
		if !remade.After(created) {
			return fmt.Errorf("the mirror %s in us is not made again: created %v", stream, remade)
		}
		return mirrorEqualsSource(ctx, js["eu"], js["us"], stream)
	})
}

// A durable that the source deletes and makes again while the mirror of us
// holds five keys costs the mirror no message and repeats none: the mirror's
// own last sequence is its position, so it stores only what comes after it.
// The mirror stays the same stream, with exactly the five keys and the three
// put after the durable came back.
func TestFederation_DurableRecreatedKeepsMirror(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	stream := bus.FederationConfigStream
	durable := bus.FederationMirrorConsumer("eu", "us")

	const n = 5
	putFederationHistory(t, js["eu"], 1, n)
	waitMirrorEqualsSource(t, js["eu"], js["us"], stream)
	_, created, err := federationStreamState(ctx, js["us"], stream)
	must.NoError(t, err)
	before, err := federationDurableInfo(ctx, js["eu"], stream, durable)
	must.NoError(t, err)

	// The durable goes, and the next pass of eu makes it again.
	must.NoError(t, js["eu"].DeleteConsumer(ctx, stream, durable))
	waitFederation(t, func() error {
		info, err := federationDurableInfo(ctx, js["eu"], stream, durable)
		if err != nil {
			return err
		}
		if !info.Created.After(before.Created) {
			return fmt.Errorf("durable %s created %v, the deleted one %v", durable, info.Created, before.Created)
		}
		return nil
	})

	putFederationHistory(t, js["eu"], n+1, n+3)
	waitMirrorEqualsSource(t, js["eu"], js["us"], stream)
	state, after, err := federationStreamState(ctx, js["us"], stream)
	must.NoError(t, err)
	must.Eq(t, uint64(n+3), state.Msgs, must.Sprintf("messages of the mirror %s in us", stream))
	must.Eq(t, created, after, must.Sprintf("the mirror %s in us was made again", stream))
}

// A durable placed ahead of its mirror never makes the mirror skip. While us
// is down, the durable of eu for us is made by hand to start five sequences
// past the mirror's last one; the next pass of eu replaces it with its own,
// which delivers from the first sequence, since the start of a durable can't
// be updated. Once us is back, its mirror holds every message of the source,
// with no marker of a skip, and is the same stream.
func TestFederation_DurableAheadNeverSkips(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	p := newFederationPKI(t)
	servers := startFederationRegionsPKI(t, p, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	stream := bus.FederationConfigStream
	want := bus.FederationDurableConfig("eu", "us", stream)

	// Three keys before and six after stay within the ten history keys the
	// pruning keeps.
	putFederationHistory(t, js["eu"], 1, 3)
	waitMirrorEqualsSource(t, js["eu"], js["us"], stream)
	state, created, err := federationStreamState(ctx, js["us"], stream)
	must.NoError(t, err)

	us := servers["us"]
	store := us.config.Bus.StoreDir
	must.NoError(t, us.Shutdown())

	ahead := want
	ahead.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
	ahead.OptStartSeq = state.LastSeq + 5
	hand := replaceFederationDurable(t, js["eu"], stream, ahead)
	must.Eq(t, jetstream.DeliverByStartSequencePolicy, hand.Config.DeliverPolicy)
	must.Eq(t, ahead.OptStartSeq, hand.Config.OptStartSeq)
	waitFederationDurableOwned(t, js["eu"], stream, want)

	putFederationHistory(t, js["eu"], 4, 9)

	fed := &config.FederationConfig{Origin: "eu", Regions: regions}
	back := startFederationServer(t, p, "us", fed, func(c *Config) { c.Bus.StoreDir = store })
	TestJoin(t, servers["eu"], back)
	backJS := federationJS(t, back)
	waitMirrorEqualsSource(t, js["eu"], backJS, stream)
	_, after, err := federationStreamState(ctx, backJS, stream)
	must.NoError(t, err)
	must.Eq(t, created, after, must.Sprintf("the mirror %s in us was made again", stream))
}

// A durable replaced by hand with one that delivers elsewhere is restored by
// the next pass of the source, and the mirror that followed the old one goes
// on: the capacity messages eu publishes after that reach the same mirror in
// us, which holds what the source holds.
func TestFederation_DurableReplacedMirrorContinues(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	stream := bus.FederationCapacityStream("eu")
	subject := bus.FederationCapacitySubject("eu")
	want := bus.FederationDurableConfig("eu", "us", stream)

	_, err := js["eu"].Publish(ctx, subject, []byte("capacity 1"))
	must.NoError(t, err)
	waitMirrorEqualsSource(t, js["eu"], js["us"], stream)
	_, created, err := federationStreamState(ctx, js["us"], stream)
	must.NoError(t, err)

	wrong := want
	wrong.DeliverSubject = "_NORCA_FEDD.eu.us.wrong"
	hand := replaceFederationDurable(t, js["eu"], stream, wrong)
	must.Eq(t, wrong.DeliverSubject, hand.Config.DeliverSubject)
	waitFederationDurableOwned(t, js["eu"], stream, want)

	var last *jetstream.PubAck
	for i := 2; i <= 4; i++ {
		last, err = js["eu"].Publish(ctx, subject, fmt.Appendf(nil, "capacity %d", i))
		must.NoError(t, err)
	}
	waitMirrorEqualsSource(t, js["eu"], js["us"], stream)
	state, after, err := federationStreamState(ctx, js["us"], stream)
	must.NoError(t, err)
	must.Eq(t, last.Sequence, state.LastSeq)
	must.Eq(t, created, after, must.Sprintf("the mirror %s in us was made again", stream))
}

// A mirror that lags while its source prunes gets every message the source
// still holds, and a marker of a skip only where the source holds none. us is
// down while eu publishes twelve more versions, objects and pointers; eu keeps
// the newest ten objects and history keys, and current only its newest
// pointer. Once us is back, its mirrors of the config and the packages equal
// their sources, its current is eu's, and every object eu lists reads back the
// same in us.
func TestFederation_LaggingMirrorAfterPrune(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	p := newFederationPKI(t)
	servers := startFederationRegionsPKI(t, p, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	streams := []string{bus.FederationConfigStream, bus.FederationPackagesStream}

	obs, err := js["eu"].ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	kv, err := js["eu"].KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	objectName := func(v uint64) string { return structs.FederationObjectName(1, v, pruneDigest("a")) }
	publish := func(v uint64) {
		t.Helper()
		_, err := obs.PutBytes(ctx, objectName(v), fmt.Appendf(nil, "package of version %d", v))
		must.NoError(t, err)
		_, err = kv.Put(ctx, structs.FederationHistoryKey(1, v), historyEntry(t))
		must.NoError(t, err)
		putFederationPointer(t, js["eu"], structs.FederationPointer{
			Epoch: 1, Version: v, Digest: pruneDigest("a"), Object: objectName(v),
		})
	}

	publish(1)
	waitMirrorEqualsSource(t, js["eu"], js["us"], streams...)
	lastSeq := map[string]uint64{}
	created := map[string]time.Time{}
	for _, name := range streams {
		state, at, err := federationStreamState(ctx, js["us"], name)
		must.NoError(t, err)
		lastSeq[name], created[name] = state.LastSeq, at
	}

	us := servers["us"]
	store := us.config.Bus.StoreDir
	must.NoError(t, us.Shutdown())

	for v := uint64(2); v <= 13; v++ {
		publish(v)
	}
	// The pruning of eu keeps the versions 4 to 13.
	var kept, keptKeys []string
	for v := uint64(4); v <= 13; v++ {
		kept = append(kept, objectName(v))
		keptKeys = append(keptKeys, "$KV."+bus.FederationConfigBucket+"."+structs.FederationHistoryKey(1, v))
	}
	slices.Sort(kept)
	slices.Sort(keptKeys)
	configStream, err := js["eu"].Stream(ctx, bus.FederationConfigStream)
	must.NoError(t, err)
	waitFederation(t, func() error {
		objects, err := listFederationObjects(ctx, js["eu"])
		if err != nil {
			return err
		}
		if !slices.Equal(kept, objects) {
			return fmt.Errorf("eu: objects %v, want %v", objects, kept)
		}
		info, err := configStream.Info(ctx, jetstream.WithSubjectFilter("$KV."+bus.FederationConfigBucket+".history.>"))
		if err != nil {
			return err
		}
		if keys := slices.Sorted(maps.Keys(info.State.Subjects)); !slices.Equal(keptKeys, keys) {
			return fmt.Errorf("eu: history keys %v, want %v", keys, keptKeys)
		}
		return nil
	})
	// The source no longer holds the message after the last one of the mirror:
	// the mirror has to skip.
	for _, name := range streams {
		source, err := js["eu"].Stream(ctx, name)
		must.NoError(t, err)
		_, err = source.GetMsg(ctx, lastSeq[name]+1)
		must.ErrorIs(t, err, jetstream.ErrMsgNotFound, must.Sprintf("%s sequence %d", name, lastSeq[name]+1))
	}

	fed := &config.FederationConfig{Origin: "eu", Regions: regions}
	back := startFederationServer(t, p, "us", fed, func(c *Config) { c.Bus.StoreDir = store })
	TestJoin(t, servers["eu"], back)
	backJS := federationJS(t, back)
	waitFederation(t, func() error {
		for _, name := range streams {
			if err := mirrorEqualsSource(ctx, js["eu"], backJS, name); err != nil {
				return err
			}
		}
		want, err := readFederationPointer(ctx, js["eu"])
		if err != nil {
			return fmt.Errorf("eu: pointer: %w", err)
		}
		got, err := readFederationPointer(ctx, backJS)
		if err != nil {
			return fmt.Errorf("us: pointer: %w", err)
		}
		if !bytes.Equal(want, got) {
			return fmt.Errorf("us: pointer %s, want %s", got, want)
		}
		objects, err := listFederationObjects(ctx, js["eu"])
		if err != nil {
			return err
		}
		for _, name := range objects {
			want, err := readFederationObject(ctx, js["eu"], name)
			if err != nil {
				return fmt.Errorf("eu: object %s: %w", name, err)
			}
			got, err := readFederationObject(ctx, backJS, name)
			if err != nil {
				return fmt.Errorf("us: object %s: %w", name, err)
			}
			if !bytes.Equal(want, got) {
				return fmt.Errorf("us: object %s holds %q, want %q", name, got, want)
			}
		}
		return nil
	})
	for _, name := range streams {
		_, at, err := federationStreamState(ctx, backJS, name)
		must.NoError(t, err)
		must.Eq(t, created[name], at, must.Sprintf("the mirror %s in us was made again", name))
	}
}

// federationDurables maps the consumers of a stream to their creation times.
func federationDurables(ctx context.Context, js jetstream.JetStream, stream string) (map[string]time.Time, error) {
	st, err := js.Stream(ctx, stream)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", stream, err)
	}
	out := map[string]time.Time{}
	lister := st.ListConsumers(ctx)
	for info := range lister.Info() {
		out[info.Name] = info.Created
	}
	if err := lister.Err(); err != nil {
		return nil, fmt.Errorf("consumers of %s: %w", stream, err)
	}
	return out, nil
}

// federationCreatedOf maps each stream named to its creation time in the copy
// js sees.
func federationCreatedOf(t *testing.T, js jetstream.JetStream, names ...string) map[string]time.Time {
	t.Helper()
	out := make(map[string]time.Time, len(names))
	for _, name := range names {
		_, at, err := federationStreamState(t.Context(), js, name)
		must.NoError(t, err)
		out[name] = at
	}
	return out
}

// reloadFederationBlock reloads the server with the block {origin, regions}.
func reloadFederationBlock(t *testing.T, s *Server, origin string, regions []string) {
	t.Helper()
	cfg := s.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: origin, Regions: slices.Clone(regions)}
	must.NoError(t, s.Reload(cfg))
}

// publishFederationReports publishes a capacity and a registry report of the
// region through js, once the region's reconcile has made its sources.
func publishFederationReports(t *testing.T, js jetstream.JetStream, region, data string) {
	t.Helper()
	for _, subject := range []string{bus.FederationCapacitySubject(region), bus.FederationRegistrySubject(region)} {
		waitFederation(t, func() error {
			_, err := js.Publish(t.Context(), subject, []byte(data))
			return err
		})
	}
}

// federationLossWarns counts the Warns of the region's log that report a loss
// of the mirror of stream, and of those the ones that rebuild it.
func federationLossWarns(logs federationLogs, region, stream string) (warns, heals int) {
	lines := logs.lines(region, "[WARN]", "lacks messages its source holds", "stream="+stream+" ")
	for _, line := range lines {
		if strings.Contains(line, "rebuilding it") {
			heals++
		}
	}
	return len(lines), heals
}

// federationMirrorSeq returns the sequence of the first message of the
// mirror of stream that js sees whose subject starts with prefix.
func federationMirrorSeq(t *testing.T, js jetstream.JetStream, stream, prefix string) uint64 {
	t.Helper()
	ctx := t.Context()
	st, err := js.Stream(ctx, stream)
	must.NoError(t, err)
	info := st.CachedInfo()
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
		msg, err := st.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		must.NoError(t, err)
		if strings.HasPrefix(msg.Subject, prefix) {
			return seq
		}
	}
	t.Fatalf("the mirror %s holds no message on %s", stream, prefix)
	return 0
}

// A mirror that can't store, because its account is full, is logged once at
// Warn with the account's storage and the limit to raise, not on every pass.
// eu's durable of us on the packages is kept.
func TestFederation_MirrorStorageFullWarnsOnce(t *testing.T) {
	regions := []string{"eu", "us"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions}
	servers := startFederationRegionListsOpts(t, newFederationPKI(t), "eu", lists, logs.capture, func(c *Config) {
		if c.Region == "us" {
			c.Bus.FederationMaxBytes = 1 << 20
		}
	})
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	stream := bus.FederationPackagesStream

	obs, err := js["eu"].ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	_, err = obs.PutBytes(ctx, structs.FederationObjectName(1, 1, pruneDigest("a")), bytes.Repeat([]byte("x"), 2<<20))
	must.NoError(t, err)

	warns := func() []string {
		return logs.lines("us", "[WARN]", "federation: the mirror", "stream="+stream+" ")
	}
	waitFederation(t, func() error {
		if got := warns(); len(got) != 1 {
			return fmt.Errorf("Warns of the mirror %s in us: %q", stream, got)
		}
		return nil
	})
	must.StrContains(t, warns()[0], "account_store=")
	must.StrContains(t, warns()[0], "bus.federation_max_bytes")
	waitFederationPasses(t, servers["us"], 5)
	must.Len(t, 1, warns(), must.Sprintf("Warns of the mirror %s in us: %q", stream, warns()))

	_, err = federationDurableInfo(ctx, js["eu"], stream, bus.FederationMirrorConsumer("eu", "us"))
	must.NoError(t, err)
}

// A mirror that lost a message its source holds is found and rebuilt. Once
// us's mirrors of eu's packages (one object of three chunks) and capacity
// are caught up, one chunk is deleted from the packages mirror and the only
// message from the capacity mirror: a stand-in for a skip, as the mirror of
// the config denies deletes. Each mirror is made again, holds what its
// source holds, and its loss is logged once. A chunk deleted again within
// the heal interval is logged once more, and the mirror is not made again.
func TestFederation_MirrorLossHealed(t *testing.T) {
	regions := []string{"eu", "us"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions}
	servers := startFederationRegionListsOpts(t, newFederationPKI(t), "eu", lists, logs.capture)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the federation lines of the log of us:\n%s", strings.Join(logs.lines("us", "federation: the mirror"), "\n"))
		}
	})
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	packages, capacity := bus.FederationPackagesStream, bus.FederationCapacityStream("eu")
	streams := []string{packages, capacity}
	chunks := "$O." + bus.FederationPackagesBucket + ".C."

	obs, err := js["eu"].ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	info, err := obs.PutBytes(ctx, structs.FederationObjectName(1, 1, pruneDigest("a")), bytes.Repeat([]byte("p"), 300<<10))
	must.NoError(t, err)
	must.Eq(t, uint32(3), info.Chunks)
	_, err = js["eu"].Publish(ctx, bus.FederationCapacitySubject("eu"), []byte("capacity of eu"))
	must.NoError(t, err)
	waitMirrorEqualsSource(t, js["eu"], js["us"], streams...)
	created := federationCreatedOf(t, js["us"], streams...)

	for _, del := range []struct {
		stream string
		seq    uint64
	}{
		{packages, federationMirrorSeq(t, js["us"], packages, chunks)},
		{capacity, federationMirrorSeq(t, js["us"], capacity, bus.FederationCapacitySubject("eu"))},
	} {
		st, err := js["us"].Stream(ctx, del.stream)
		must.NoError(t, err)
		must.NoError(t, st.DeleteMsg(ctx, del.seq))
	}

	waitFederation(t, func() error {
		for _, name := range streams {
			_, at, err := federationStreamState(ctx, js["us"], name)
			if err != nil {
				return err
			}
			if !at.After(created[name]) {
				return fmt.Errorf("the mirror %s in us is not made again", name)
			}
			if err := mirrorEqualsSource(ctx, js["eu"], js["us"], name); err != nil {
				return err
			}
		}
		return nil
	})
	for _, name := range streams {
		warns, heals := federationLossWarns(logs, "us", name)
		must.Eq(t, 1, warns, must.Sprintf("loss Warns of %s in us", name))
		must.Eq(t, 1, heals, must.Sprintf("heals of %s in us", name))
		must.SliceNotEmpty(t, logs.lines("us", "[WARN]", "stream="+name+" ", "source_region=eu", "missing=1"))
	}
	healed := federationCreatedOf(t, js["us"], streams...)

	// Another loss within the heal interval: logged, not healed.
	st, err := js["us"].Stream(ctx, packages)
	must.NoError(t, err)
	must.NoError(t, st.DeleteMsg(ctx, federationMirrorSeq(t, js["us"], packages, chunks)))
	waitFederation(t, func() error {
		if warns, _ := federationLossWarns(logs, "us", packages); warns != 2 {
			return fmt.Errorf("%d loss Warns of %s in us, want 2", warns, packages)
		}
		return nil
	})
	waitFederationPasses(t, servers["us"], 3)
	warns, heals := federationLossWarns(logs, "us", packages)
	must.Eq(t, 2, warns, must.Sprintf("loss Warns of %s in us", packages))
	must.Eq(t, 1, heals, must.Sprintf("heals of %s in us", packages))
	must.Eq(t, healed, federationCreatedOf(t, js["us"], streams...), must.Sprint("a mirror was made again within the heal interval"))
}

// A durable reset ahead by hand at the source, past the messages the mirror
// still lacks, ends with a complete mirror: us's mirror of the config holds
// every history key and current, whichever of NATS's own retry, the reset of
// the mirror's region or the rebuild of a lost message came first, and the
// mirror is rebuilt at most once.
func TestFederation_DurableResetAheadHealed(t *testing.T) {
	regions := []string{"eu", "us"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions}
	servers := startFederationRegionListsOpts(t, newFederationPKI(t), "eu", lists, logs.capture)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	stream := bus.FederationConfigStream
	durable := bus.FederationMirrorConsumer("eu", "us")

	d := pruneDigest("a")
	putFederationPointer(t, js["eu"], structs.FederationPointer{
		Epoch: 1, Version: 1, Digest: d, Object: structs.FederationObjectName(1, 1, d),
	})
	putFederationHistory(t, js["eu"], 1, 2)
	waitMirrorEqualsSource(t, js["eu"], js["us"], stream)
	state, _, err := federationStreamState(ctx, js["us"], stream)
	must.NoError(t, err)

	_, err = js["eu"].ResetConsumerToSequence(ctx, stream, durable, state.LastSeq+3)
	must.NoError(t, err)
	putFederationHistory(t, js["eu"], 3, 7)
	putFederationPointer(t, js["eu"], structs.FederationPointer{
		Epoch: 1, Version: 7, Digest: d, Object: structs.FederationObjectName(1, 7, d),
	})

	want := []string{"$KV." + bus.FederationConfigBucket + "." + structs.FederationCurrentKey}
	for v := uint64(1); v <= 7; v++ {
		want = append(want, "$KV."+bus.FederationConfigBucket+"."+structs.FederationHistoryKey(1, v))
	}
	slices.Sort(want)
	waitFederation(t, func() error {
		if err := mirrorEqualsSource(ctx, js["eu"], js["us"], stream); err != nil {
			return err
		}
		mirror, err := js["us"].Stream(ctx, stream)
		if err != nil {
			return err
		}
		info, err := mirror.Info(ctx, jetstream.WithSubjectFilter(">"))
		if err != nil {
			return err
		}
		if got := slices.Sorted(maps.Keys(info.State.Subjects)); !slices.Equal(want, got) {
			return fmt.Errorf("the mirror %s in us holds %v, want %v", stream, got, want)
		}
		return nil
	})
	waitFederationPasses(t, servers["us"], 3)
	must.NoError(t, mirrorEqualsSource(ctx, js["eu"], js["us"], stream))
	_, heals := federationLossWarns(logs, "us", stream)
	must.LessEq(t, 1, heals, must.Sprintf("heals of %s in us", stream))
}

// A mirror whose region prunes a version before the source's region does is
// no loss: us prunes its mirrors of eu's packages and config of eleven
// versions first, so they lack the oldest version, which eu still holds. Over
// three passes us rebuilds neither and logs no loss, nor after eu prunes too.
// The prune loops wait an hour, so each region prunes when the test says.
func TestFederation_MirrorPrunedFirstNoHeal(t *testing.T) {
	regions := []string{"eu", "us"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions}
	servers := startFederationRegionListsOpts(t, newFederationPKI(t), "eu", lists, logs.capture, func(c *Config) {
		c.FederationPruneInterval = time.Hour
	})
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	streams := []string{bus.FederationConfigStream, bus.FederationPackagesStream}

	obs, err := js["eu"].ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	kv, err := js["eu"].KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	d := pruneDigest("a")
	objectName := func(v uint64) string { return structs.FederationObjectName(1, v, d) }
	const versions = federationKeepVersions + 1
	for v := uint64(1); v <= versions; v++ {
		_, err := obs.PutBytes(ctx, objectName(v), fmt.Appendf(nil, "package of version %d", v))
		must.NoError(t, err)
		_, err = kv.Put(ctx, structs.FederationHistoryKey(1, v), historyEntry(t))
		must.NoError(t, err)
	}
	putFederationPointer(t, js["eu"], structs.FederationPointer{Epoch: 1, Version: versions, Digest: d, Object: objectName(versions)})
	waitMirrorEqualsSource(t, js["eu"], js["us"], streams...)
	created := federationCreatedOf(t, js["us"], streams...)

	noLoss := func() {
		t.Helper()
		must.Eq(t, created, federationCreatedOf(t, js["us"], streams...), must.Sprint("us rebuilt a mirror"))
		for _, name := range streams {
			warns, _ := federationLossWarns(logs, "us", name)
			must.Eq(t, 0, warns, must.Sprintf("loss Warns of %s in us:\n%s", name,
				strings.Join(logs.lines("us", "federation: the mirror"), "\n")))
		}
	}

	// us prunes first: its mirrors lack version 1, which eu still holds.
	must.NoError(t, servers["us"].pruneFederationPass(ctx, js["us"]))
	_, err = readFederationObject(ctx, js["us"], objectName(1))
	must.Error(t, err, must.Sprint("us kept the oldest object"))
	_, err = readFederationObject(ctx, js["eu"], objectName(1))
	must.NoError(t, err)
	waitFederationPasses(t, servers["us"], 3)
	noLoss()

	// eu prunes too.
	must.NoError(t, servers["eu"].pruneFederationPass(ctx, js["eu"]))
	_, err = readFederationObject(ctx, js["eu"], objectName(1))
	must.Error(t, err, must.Sprint("eu kept the oldest object"))
	waitFederationPasses(t, servers["us"], 3)
	noLoss()
}

// A region added to the lists one region after the other. eu, the origin, and
// us list [eu us]; ap starts with [eu us ap], and eu refuses its link. Once eu
// lists ap:
//   - ap links, and mirrors eu's four streams whole;
//   - eu's sources gain the durables of ap;
//   - us does not list ap yet, so it has no durable for ap. The reset of that
//     durable, before ap's mirror of us's capacity is made, gets no answer,
//     and the reset blocks the mirror: it waits, without an error of the
//     reconcile. ap's read of the stream info of us is answered, so the probe
//     of us does not block it.
//
// Once us lists ap too, ap and us mirror each other. The mirrors us had are
// the same streams and follow new messages, and no link is closed for a
// permission violation.
func TestFederation_RegionAdded(t *testing.T) {
	full := []string{"eu", "us", "ap"}
	pair := []string{"eu", "us"}
	logs := newFederationLogs(full...)
	servers := startFederationRegionListsOpts(t, newFederationPKI(t), "eu",
		map[string][]string{"eu": pair, "us": pair, "ap": full}, logs.capture)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	eu, us, ap := servers["eu"], servers["us"], servers["ap"]
	listed := map[string]*Server{"eu": eu, "us": us}
	waitFederationStreams(t, listed, js, "eu", pair)
	waitFederationTree(t, listed, "eu")
	must.SliceEmpty(t, ap.bus.FederationLinks(), must.Sprint("eu took the link of ap"))

	// A pointer and its object in eu, and the reports of every region.
	d := pruneDigest("a")
	object := structs.FederationObjectName(1, 1, d)
	obs, err := js["eu"].ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	_, err = obs.PutBytes(ctx, object, []byte("package 1.1"))
	must.NoError(t, err)
	putFederationPointer(t, js["eu"], structs.FederationPointer{Epoch: 1, Version: 1, Digest: d, Object: object})
	for _, region := range full {
		publishFederationReports(t, js[region], region, "report of "+region)
	}
	euStreams := federationSourceStreams("eu")
	waitMirrorEqualsSource(t, js["eu"], js["us"], euStreams...)
	kept := []string{bus.FederationConfigStream, bus.FederationCapacityStream("eu")}
	created := federationCreatedOf(t, js["us"], kept...)

	// eu lists ap: ap links and mirrors eu, and eu's sources gain the
	// durables of ap.
	reloadFederationBlock(t, eu, "eu", full)
	waitFederationTree(t, servers, "eu")
	waitMirrorEqualsSource(t, js["eu"], js["ap"], euStreams...)
	euToAP := bus.FederationMirrorConsumer("eu", "ap")
	waitFederation(t, func() error {
		for _, name := range euStreams {
			durables, err := federationDurables(ctx, js["eu"], name)
			if err != nil {
				return fmt.Errorf("eu: %w", err)
			}
			if _, ok := durables[euToAP]; !ok {
				return fmt.Errorf("eu: %s has no durable %s: %v", name, euToAP, slices.Sorted(maps.Keys(durables)))
			}
		}
		return nil
	})

	// us has no durable for ap yet: its reset blocks ap's mirrors of us.
	usToAP := bus.FederationMirrorConsumer("us", "ap")
	usStreams := []string{bus.FederationCapacityStream("us"), bus.FederationRegistryStream("us")}
	waitFederationPasses(t, ap, 3)
	for _, name := range usStreams {
		_, err := js["ap"].Stream(ctx, name)
		must.ErrorIs(t, err, jetstream.ErrStreamNotFound, must.Sprintf("ap mirrors %s before us lists ap", name))
		must.SliceNotEmpty(t, logs.lines("ap", "the mirror waits", "stream="+name),
			must.Sprintf("ap logged no wait of its mirror of %s on the reset", name))
		durables, err := federationDurables(ctx, js["us"], name)
		must.NoError(t, err)
		must.MapNotContainsKey(t, durables, usToAP)
	}
	must.SliceEmpty(t, logs.lines("ap", "[WARN]", usToAP), must.Sprint("the failed reset ended a pass of ap"))
	must.SliceEmpty(t, logs.lines("ap", "[ERROR]", usToAP), must.Sprint("the failed reset ended a pass of ap"))

	// us lists ap: ap and us mirror each other.
	reloadFederationBlock(t, us, "eu", full)
	waitMirrorEqualsSource(t, js["us"], js["ap"], usStreams...)
	waitMirrorEqualsSource(t, js["ap"], js["us"], bus.FederationCapacityStream("ap"), bus.FederationRegistryStream("ap"))

	// The mirrors us had are the same streams, and follow new messages.
	putFederationHistory(t, js["eu"], 2, 2)
	_, err = js["eu"].Publish(ctx, bus.FederationCapacitySubject("eu"), []byte("eu after the change"))
	must.NoError(t, err)
	waitMirrorEqualsSource(t, js["eu"], js["us"], kept...)
	must.Eq(t, created, federationCreatedOf(t, js["us"], kept...), must.Sprint("us made a mirror of eu again"))

	waitFederationTree(t, servers, "eu")
	waitFederationStreams(t, servers, js, "eu", full)
	logs.mustNoLinkViolation(t)
}

// A reload that drops a region from the list removes the mirrors of its
// streams, its durables and its link; the mirrors of the regions that stay
// keep their sequences, the mirrors and durables between them are the same
// ones and follow new messages, and the dropped region gets nothing new. No
// link is closed for a permission violation.
func TestFederation_RegionDropped(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions, "ap": regions}
	servers := startFederationRegionListsOpts(t, newFederationPKI(t), "eu", lists, logs.capture)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	eu, us := servers["eu"], servers["us"]
	waitFederationStreams(t, servers, js, "eu", regions)

	// The capacity and registry of us reach the mirrors in eu and ap, and a
	// key put in eu reaches ap.
	for _, subject := range []string{bus.FederationCapacitySubject("us"), bus.FederationRegistrySubject("us")} {
		_, err := js["us"].Publish(ctx, subject, []byte("report of us"))
		must.NoError(t, err)
	}
	kv, err := js["eu"].KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	first, err := kv.Put(ctx, structs.FederationHistoryKey(1, 1), []byte("{}"))
	must.NoError(t, err)
	usMirrors := []string{bus.FederationCapacityStream("us"), bus.FederationRegistryStream("us")}
	waitFederation(t, func() error {
		for _, region := range []string{"eu", "ap"} {
			for _, name := range usMirrors {
				state, _, err := federationStreamState(ctx, js[region], name)
				if err != nil {
					return fmt.Errorf("%s: %s: %w", region, name, err)
				}
				if state.LastSeq != 1 {
					return fmt.Errorf("%s: %s has last sequence %d, want 1", region, name, state.LastSeq)
				}
			}
		}
		state, _, err := federationStreamState(ctx, js["ap"], bus.FederationConfigStream)
		if err != nil {
			return err
		}
		if state.LastSeq != first {
			return fmt.Errorf("ap: %s has last sequence %d, want %d", bus.FederationConfigStream, state.LastSeq, first)
		}
		return nil
	})
	type mirrorState struct {
		LastSeq uint64
		Created time.Time
	}
	before := map[string]mirrorState{}
	for _, region := range []string{"eu", "ap"} {
		for _, name := range usMirrors {
			state, created, err := federationStreamState(ctx, js[region], name)
			must.NoError(t, err)
			before[region+"/"+name] = mirrorState{LastSeq: state.LastSeq, Created: created}
		}
	}
	// The durables of us on eu's sources, and us's mirrors that follow them.
	euStreams := federationSourceStreams("eu")
	euToUS, euToAP := bus.FederationMirrorConsumer("eu", "us"), bus.FederationMirrorConsumer("eu", "ap")
	usToAP := bus.FederationMirrorConsumer("us", "ap")
	durablesBefore := map[string]time.Time{}
	waitFederation(t, func() error {
		for _, name := range euStreams {
			durables, err := federationDurables(ctx, js["eu"], name)
			if err != nil {
				return fmt.Errorf("eu: %w", err)
			}
			at, ok := durables[euToUS]
			if !ok {
				return fmt.Errorf("eu: %s has no durable %s", name, euToUS)
			}
			durablesBefore[name] = at
		}
		return nil
	})
	usOfEU := federationCreatedOf(t, js["us"], euStreams...)

	// eu and us drop ap; ap keeps its block, which its own validation would
	// refuse without itself.
	dropped := []string{"eu", "us"}
	for _, s := range []*Server{eu, us} {
		reloadFederationBlock(t, s, "eu", dropped)
	}
	waitFederationStreams(t, map[string]*Server{"eu": eu, "us": us}, js, "eu", dropped)

	// The durables of ap go from the sources of eu and us; those of us stay
	// as they were.
	waitFederation(t, func() error {
		for _, name := range euStreams {
			durables, err := federationDurables(ctx, js["eu"], name)
			if err != nil {
				return fmt.Errorf("eu: %w", err)
			}
			if _, ok := durables[euToAP]; ok {
				return fmt.Errorf("eu: %s still has the durable %s", name, euToAP)
			}
		}
		for _, name := range usMirrors {
			durables, err := federationDurables(ctx, js["us"], name)
			if err != nil {
				return fmt.Errorf("us: %w", err)
			}
			if _, ok := durables[usToAP]; ok {
				return fmt.Errorf("us: %s still has the durable %s", name, usToAP)
			}
		}
		return nil
	})
	for _, name := range euStreams {
		durables, err := federationDurables(ctx, js["eu"], name)
		must.NoError(t, err)
		must.Eq(t, durablesBefore[name], durables[euToUS], must.Sprintf("the durable %s on %s was made again", euToUS, name))
	}
	waitFederation(t, func() error {
		got, err := federationLinkRegions(eu, false)
		if err != nil {
			return err
		}
		if !slices.Equal(got, []string{"us"}) {
			return fmt.Errorf("links of eu: %v, want [us]", got)
		}
		if links := servers["ap"].bus.FederationLinks(); len(links) > 0 {
			return fmt.Errorf("links of ap: %+v", links)
		}
		return nil
	})

	// A new key and a new capacity report in eu reach us, not ap; us's
	// mirrors of eu are the same streams.
	apBefore, _, err := federationStreamState(ctx, js["ap"], bus.FederationConfigStream)
	must.NoError(t, err)
	ack, err := kv.Put(ctx, structs.FederationHistoryKey(1, 2), []byte("{}"))
	must.NoError(t, err)
	_, err = js["eu"].Publish(ctx, bus.FederationCapacitySubject("eu"), []byte("eu without ap"))
	must.NoError(t, err)
	waitFederation(t, func() error {
		state, _, err := federationStreamState(ctx, js["us"], bus.FederationConfigStream)
		if err != nil {
			return err
		}
		if state.LastSeq != ack {
			return fmt.Errorf("us: %s has last sequence %d, want %d", bus.FederationConfigStream, state.LastSeq, ack)
		}
		return nil
	})
	waitMirrorEqualsSource(t, js["eu"], js["us"], euStreams...)
	must.Eq(t, usOfEU, federationCreatedOf(t, js["us"], euStreams...), must.Sprint("us made a mirror of eu again"))
	time.Sleep(3 * time.Second)
	apAfter, _, err := federationStreamState(ctx, js["ap"], bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, apBefore.LastSeq, apAfter.LastSeq, must.Sprint("the mirror of ap grew"))

	// The mirrors of us in eu and ap are the same streams, with their
	// sequences.
	for _, region := range []string{"eu", "ap"} {
		for _, name := range usMirrors {
			state, created, err := federationStreamState(ctx, js[region], name)
			must.NoError(t, err)
			must.Eq(t, before[region+"/"+name], mirrorState{LastSeq: state.LastSeq, Created: created},
				must.Sprintf("%s in %s", name, region))
		}
	}
	logs.mustNoLinkViolation(t)
}

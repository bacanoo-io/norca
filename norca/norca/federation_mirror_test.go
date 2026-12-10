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

// A reload that drops a region from the list removes the mirrors of its
// streams and its link; the mirrors of the regions that stay keep their
// sequences, and the dropped region gets nothing new.
func TestFederation_RegionDropped(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	servers := startFederationRegions(t, "eu", regions...)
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

	// eu and us drop ap; ap keeps its block, which its own validation would
	// refuse without itself.
	dropped := []string{"eu", "us"}
	for _, s := range []*Server{eu, us} {
		cfg := s.GetConfig().Copy()
		cfg.Federation = &config.FederationConfig{Origin: "eu", Regions: dropped}
		must.NoError(t, s.Reload(cfg))
	}
	waitFederationStreams(t, map[string]*Server{"eu": eu, "us": us}, js, "eu", dropped)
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

	// A new key in eu reaches us, not ap.
	apBefore, _, err := federationStreamState(ctx, js["ap"], bus.FederationConfigStream)
	must.NoError(t, err)
	ack, err := kv.Put(ctx, structs.FederationHistoryKey(1, 2), []byte("{}"))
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
}

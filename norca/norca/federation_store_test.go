// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// startFederationJoiner starts another ACL server of the region with the
// certificate of server.<region>.norca from p and the federation block,
// without bootstrapping: it joins the Raft cluster of the region once it is
// joined in Serf. opts change the configuration last.
func startFederationJoiner(t *testing.T, p *federationPKI, region string, fed *config.FederationConfig, opts ...func(*Config)) *Server {
	t.Helper()
	enable := enableFederation(t, fed.Copy())
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.ACLEnabled = true
		c.BootstrapExpect = 0
		c.Region = region
		c.AuthoritativeRegion = region
		c.TLSConfig = p.agentTLS("server." + region + ".norca")
		for _, opt := range opts {
			opt(c)
		}
	})
	t.Cleanup(cleanup)
	return s
}

// startClusteredFederationRegion starts a region of n servers with the
// certificates of p and the federation block: the first bootstraps the Raft
// cluster of the region (startFederationServer), the others join it
// (startFederationJoiner), and all are joined in Serf. The first starts with
// a standalone bus, whose store the bus moves aside once the others join. It
// waits until every bus is clustered and the Raft configuration of every
// server holds the n servers, and returns the servers, the first one first.
// opts change the configuration of every server last.
func startClusteredFederationRegion(t *testing.T, p *federationPKI, region string, fed *config.FederationConfig, n int, opts ...func(*Config)) []*Server {
	t.Helper()
	servers := []*Server{startFederationServer(t, p, region, fed, opts...)}
	for range n - 1 {
		servers = append(servers, startFederationJoiner(t, p, region, fed, opts...))
	}
	TestJoin(t, servers...)
	for _, s := range servers {
		testutil.WaitForLeader(t, s.RPC)
	}
	waitFederation(t, func() error {
		for _, s := range servers {
			if !s.bus.Clustered() {
				return fmt.Errorf("%s: the bus is not clustered yet", s.config.NodeName)
			}
			if got := s.raftServers(); got != n {
				return fmt.Errorf("%s: %d servers in the Raft configuration, want %d", s.config.NodeName, got, n)
			}
		}
		return nil
	})
	return servers
}

// federationRegionLeader waits for the Raft leader among the servers of a
// region, the server that runs the federation loops, and returns it.
func federationRegionLeader(t *testing.T, servers []*Server) *Server {
	t.Helper()
	var leader *Server
	waitFederation(t, func() error {
		for _, s := range servers {
			if s.IsLeader() {
				leader = s
				return nil
			}
		}
		return errors.New("no server of the region leads")
	})
	return leader
}

// moveFederationLeader moves the Raft leadership of a region away from its
// leader, and waits for another server of the region to lead. It returns the
// new leader.
func moveFederationLeader(t *testing.T, servers []*Server) *Server {
	t.Helper()
	old := federationRegionLeader(t, servers)
	must.NoError(t, old.raft.LeadershipTransfer().Error())
	var leader *Server
	waitFederation(t, func() error {
		for _, s := range servers {
			if s != old && s.IsLeader() {
				leader = s
				return nil
			}
		}
		return fmt.Errorf("%s still leads", old.config.NodeName)
	})
	return leader
}

// checkClusteredFederationStreams checks that the account FEDERATION of the
// server of region holds exactly the streams of the federation {origin,
// regions}, the sources of the region and a mirror of every other stream
// that follows its source (federationMirrorOK), each with n replicas: the
// configured count, and n-1 peers besides the leader, all current.
func checkClusteredFederationStreams(ctx context.Context, js jetstream.JetStream, region, origin string, regions []string, n int) error {
	var want []string
	for _, spec := range bus.FederationStreamSpecs(origin, regions) {
		want = append(want, spec.Name)
		stream, err := js.Stream(ctx, spec.Name)
		if err != nil {
			return fmt.Errorf("%s: stream %s: %w", region, spec.Name, err)
		}
		info := stream.CachedInfo()
		mirror := spec.SourceRegion != region
		if mirror != federationMirrorOK(info, spec, region) || (!mirror && info.Config.Mirror != nil) {
			return fmt.Errorf("%s: %s has the mirror %+v, want a mirror: %v", region, spec.Name, info.Config.Mirror, mirror)
		}
		if err := checkFederationPeers(region, spec.Name, info.Config.Replicas, info.Cluster, n); err != nil {
			return err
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

// checkFederationPeers checks that a stream or durable named name has n
// replicas: the configured count (0 for a durable that takes those of its
// stream), and n-1 current peers besides its leader.
func checkFederationPeers(region, name string, replicas int, cluster *jetstream.ClusterInfo, n int) error {
	if replicas != n && replicas != 0 {
		return fmt.Errorf("%s: %s has %d replicas configured, want %d", region, name, replicas, n)
	}
	if n == 1 {
		return nil
	}
	if cluster == nil || cluster.Leader == "" {
		return fmt.Errorf("%s: %s has no leader", region, name)
	}
	if len(cluster.Replicas) != n-1 {
		return fmt.Errorf("%s: %s has %d peers besides its leader, want %d", region, name, len(cluster.Replicas), n-1)
	}
	for _, peer := range cluster.Replicas {
		if !peer.Current || peer.Offline {
			return fmt.Errorf("%s: the peer %s of %s is not current", region, peer.Name, name)
		}
	}
	return nil
}

// checkFederationStreamPeers checks that the stream name that js sees has the
// replicas of a region of n servers (checkFederationPeers).
func checkFederationStreamPeers(ctx context.Context, js jetstream.JetStream, region, name string, n int) error {
	stream, err := js.Stream(ctx, name)
	if err != nil {
		return fmt.Errorf("%s: stream %s: %w", region, name, err)
	}
	info := stream.CachedInfo()
	return checkFederationPeers(region, name, info.Config.Replicas, info.Cluster, n)
}

// checkFederationDurablePeers checks that the durable name on stream has the
// replicas of a stream of n servers (checkFederationPeers), and returns its
// info.
func checkFederationDurablePeers(ctx context.Context, js jetstream.JetStream, region, stream, name string, n int) (*jetstream.ConsumerInfo, error) {
	info, err := federationDurableInfo(ctx, js, stream, name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", region, err)
	}
	return info, checkFederationPeers(region, stream+"/"+name, info.Config.Replicas, info.Cluster, n)
}

// federationStepDown asks the JetStream API of the server js is connected to
// for a new leader of the stream, or of its consumer when consumer is not
// empty, and checks that the answer is a success.
func federationStepDown(t *testing.T, js jetstream.JetStream, stream, consumer string) {
	t.Helper()
	subject := "$JS.API.STREAM.LEADER.STEPDOWN." + stream
	if consumer != "" {
		subject = "$JS.API.CONSUMER.LEADER.STEPDOWN." + stream + "." + consumer
	}
	answer, err := js.Conn().Request(subject, nil, 10*time.Second)
	must.NoError(t, err)
	var stepdown struct {
		Error   *natsserver.ApiError `json:"error,omitempty"`
		Success bool                 `json:"success,omitempty"`
	}
	must.NoError(t, json.Unmarshal(answer.Data, &stepdown))
	must.Nil(t, stepdown.Error, must.Sprintf("the step down of %s", subject))
	must.True(t, stepdown.Success, must.Sprintf("the step down of %s", subject))
}

// checkFederationOutgoingLink checks that the server holds exactly one
// FEDERATION leaf connection, solicited by it, to the origin (Leafz of its
// own embedded server).
func checkFederationOutgoingLink(s *Server, origin string) error {
	links := s.bus.FederationLinks()
	if len(links) != 1 || !links[0].Outgoing || links[0].Region != origin {
		return fmt.Errorf("%s: federation links %+v, want one outgoing link to %s", s.config.NodeName, links, origin)
	}
	return nil
}

// federationStreamLeader is the server that leads the stream.
func federationStreamLeader(ctx context.Context, js jetstream.JetStream, name string) (string, error) {
	stream, err := js.Stream(ctx, name)
	if err != nil {
		return "", err
	}
	info := stream.CachedInfo()
	if info.Cluster == nil || info.Cluster.Leader == "" {
		return "", fmt.Errorf("%s has no leader", name)
	}
	return info.Cluster.Leader, nil
}

// waitFederationObject waits until the copy of fed-packages js sees holds
// the object with the payload.
func waitFederationObject(t *testing.T, js jetstream.JetStream, region, name string, payload []byte) {
	t.Helper()
	waitFederation(t, func() error {
		got, err := readFederationObject(t.Context(), js, name)
		if err != nil {
			return fmt.Errorf("%s: object %s: %w", region, name, err)
		}
		if !bytes.Equal(payload, got) {
			return fmt.Errorf("%s: object %s has %d bytes, want %d", region, name, len(got), len(payload))
		}
		return nil
	})
}

// When a second server joins a single-server spoke, its bus becomes clustered
// and moves its standalone store aside; the FEDERATION streams are carried
// over with their sequences. The source of the region's capacity and the
// mirrors of the origin keep their last sequences and get the replicas of
// the cluster, every server of the spoke holds its own link to the origin,
// the origin's mirror of the capacity goes on with the next sequence, and
// the spoke's mirror of the packages follows on whichever server leads it.
// The move carries no consumer over: the reconcile of the spoke makes the
// durables of the origin on its capacity and registry again, and the next
// capacity report reaches the origin's mirror through the new durable.
func TestFederation_StoreMoveKeepsMirrors(t *testing.T) {
	regions := []string{"eu", "us"}
	p := newFederationPKI(t)
	servers := startFederationRegionsPKI(t, p, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	eu, us1 := servers["eu"], servers["us"]
	waitFederationStreams(t, servers, js, "eu", regions)
	must.False(t, us1.bus.Clustered())

	// Four capacity reports of us, and an object put in eu.
	capacitySubject := bus.FederationCapacitySubject("us")
	capacityStream := bus.FederationCapacityStream("us")
	for i := 1; i <= 4; i++ {
		ack, err := js["us"].Publish(ctx, capacitySubject, []byte("capacity "+strconv.Itoa(i)))
		must.NoError(t, err)
		must.Eq(t, uint64(i), ack.Sequence)
	}
	obs, err := js["eu"].ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64<<10/16)
	first := structs.FederationObjectName(1, 1, pruneDigest("a"))
	_, err = obs.PutBytes(ctx, first, payload)
	must.NoError(t, err)
	waitFederation(t, func() error {
		state, _, err := federationStreamState(ctx, js["eu"], capacityStream)
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		if state.LastSeq != 4 {
			return fmt.Errorf("eu: %s has last sequence %d, want 4", capacityStream, state.LastSeq)
		}
		return nil
	})
	waitFederationObject(t, js["us"], "us", first, payload)

	// The last sequences of the streams of us before the move.
	specs := map[string]bus.FederationStreamSpec{}
	before := map[string]uint64{}
	for _, spec := range bus.FederationStreamSpecs("eu", regions) {
		state, _, err := federationStreamState(ctx, js["us"], spec.Name)
		must.NoError(t, err)
		specs[spec.Name] = spec
		before[spec.Name] = state.LastSeq
	}
	must.Eq(t, uint64(4), before[capacityStream])
	must.Positive(t, before[bus.FederationPackagesStream])

	// The generation of the capacity source of us, recorded by eu's mirror.
	meta, err := federationStreamMeta(ctx, js["us"], capacityStream)
	must.NoError(t, err)
	generation := meta[bus.MetaFederationGeneration]
	must.NotEq(t, "", generation)
	var mirrorCreated time.Time
	waitFederation(t, func() error {
		info, err := federationMirrorGeneration(ctx, js["eu"], "eu", capacityStream, generation)
		if err != nil {
			return err
		}
		mirrorCreated = info.Created
		return nil
	})

	// The durables of eu on the capacity and the registry of us. The move of
	// the store carries no consumer over.
	durable := bus.FederationMirrorConsumer("us", "eu")
	usSources := []string{capacityStream, bus.FederationRegistryStream("us")}
	durableCreated := map[string]time.Time{}
	for _, name := range usSources {
		info, err := federationDurableInfo(ctx, js["us"], name, durable)
		must.NoError(t, err)
		durableCreated[name] = info.Created
	}

	// A second server joins us: both buses become clustered. eu's mirror of
	// the capacity of us backs off while us is between stores, so the checks
	// wait as long as waitFederation does.
	us2 := startFederationJoiner(t, p, "us", &config.FederationConfig{Origin: "eu", Regions: regions})
	TestJoin(t, us1, us2)
	testutil.WaitForLeader(t, us2.RPC)
	waitFederation(t, func() error {
		for _, s := range []*Server{us1, us2} {
			if !s.bus.Clustered() {
				return fmt.Errorf("%s: the bus is not clustered yet", s.config.NodeName)
			}
		}
		for name, want := range before {
			stream, err := js["us"].Stream(ctx, name)
			if err != nil {
				return fmt.Errorf("us: %s: %w", name, err)
			}
			info := stream.CachedInfo()
			if info.State.LastSeq != want {
				return fmt.Errorf("us: %s has last sequence %d, want %d", name, info.State.LastSeq, want)
			}
			if info.Config.Replicas != 2 {
				return fmt.Errorf("us: %s has %d replicas, want 2", name, info.Config.Replicas)
			}
			spec := specs[name]
			mirror := spec.SourceRegion != "us"
			if mirror != federationMirrorOK(info, spec, "us") || (!mirror && info.Config.Mirror != nil) {
				return fmt.Errorf("us: %s has the mirror %+v, want a mirror: %v", name, info.Config.Mirror, mirror)
			}
		}
		// Every server of us holds its own link, so a mirror whose stream leader is on
		// another server keeps following; eu takes both.
		for _, s := range []*Server{us1, us2} {
			if err := checkFederationOutgoingLink(s, "eu"); err != nil {
				return err
			}
		}
		got, err := federationLinkRegions(eu, false)
		if err != nil {
			return err
		}
		if !slices.Equal(got, []string{"us", "us"}) {
			return fmt.Errorf("links of eu: %v, want [us us]", got)
		}
		return nil
	})
	_, err = os.Stat(filepath.Join(us1.bus.StandaloneStoreDir(), busFederationCarriedOverMarker))
	must.NoError(t, err)

	// The reconcile of us made the durables of eu again, after the move.
	waitFederation(t, func() error {
		for _, name := range usSources {
			info, err := federationDurableInfo(ctx, js["us"], name, durable)
			if err != nil {
				return fmt.Errorf("us: %w", err)
			}
			if !info.Created.After(durableCreated[name]) {
				return fmt.Errorf("us: the durable %s on %s was created %v, before the move (%v)",
					durable, name, info.Created, durableCreated[name])
			}
		}
		return nil
	})

	// The fifth report of us is the fifth in eu's mirror.
	ack, err := js["us"].Publish(ctx, capacitySubject, []byte("capacity 5"))
	must.NoError(t, err)
	must.Eq(t, uint64(5), ack.Sequence)
	waitFederation(t, func() error {
		stream, err := js["eu"].Stream(ctx, capacityStream)
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		msg, err := stream.GetLastMsgForSubject(ctx, capacitySubject)
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		if msg.Sequence != 5 || string(msg.Data) != "capacity 5" {
			return fmt.Errorf("eu: last capacity of us is %d %q, want 5", msg.Sequence, msg.Data)
		}
		return nil
	})
	// It came through the durable made after the move, and eu's mirror holds
	// what the source holds.
	waitMirrorEqualsSource(t, js["us"], js["eu"], capacityStream)

	// The carried-over source keeps its generation, so eu's mirror is the
	// same stream, with the same record.
	meta, err = federationStreamMeta(ctx, js["us"], capacityStream)
	must.NoError(t, err)
	must.Eq(t, generation, meta[bus.MetaFederationGeneration])
	info, err := federationMirrorGeneration(ctx, js["eu"], "eu", capacityStream, generation)
	must.NoError(t, err)
	must.Eq(t, mirrorCreated, info.Created, must.Sprint("eu's mirror of the capacity of us was made again"))

	// A new object of eu reaches us.
	second := structs.FederationObjectName(1, 2, pruneDigest("a"))
	_, err = obs.PutBytes(ctx, second, []byte("second package"))
	must.NoError(t, err)
	waitFederationObject(t, js["us"], "us", second, []byte("second package"))

	// The mirror of the packages moves to the other server of us and goes on
	// following eu through that server's link.
	leader, err := federationStreamLeader(ctx, js["us"], bus.FederationPackagesStream)
	must.NoError(t, err)
	answer, err := js["us"].Conn().Request("$JS.API.STREAM.LEADER.STEPDOWN."+bus.FederationPackagesStream, nil, 10*time.Second)
	must.NoError(t, err)
	var stepdown natsserver.JSApiStreamLeaderStepDownResponse
	must.NoError(t, json.Unmarshal(answer.Data, &stepdown))
	must.Nil(t, stepdown.Error)
	must.True(t, stepdown.Success)
	waitFederation(t, func() error {
		got, err := federationStreamLeader(ctx, js["us"], bus.FederationPackagesStream)
		if err != nil {
			return err
		}
		if got == leader {
			return fmt.Errorf("%s is still led by %s", bus.FederationPackagesStream, leader)
		}
		return nil
	})
	third := structs.FederationObjectName(1, 3, pruneDigest("a"))
	_, err = obs.PutBytes(ctx, third, []byte("third package"))
	must.NoError(t, err)
	waitFederationObject(t, js["us"], "us", third, []byte("third package"))
}

// federationMirrorGeneration checks that the mirror of name that js sees
// records the generation of its source, and returns its info.
func federationMirrorGeneration(ctx context.Context, js jetstream.JetStream, region, name, generation string) (*jetstream.StreamInfo, error) {
	stream, err := js.Stream(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("%s: %s: %w", region, name, err)
	}
	info := stream.CachedInfo()
	if got := info.Config.Metadata[bus.MetaFederationSourceGeneration]; got != generation {
		return nil, fmt.Errorf("%s: %s records the source generation %q, want %q", region, name, got, generation)
	}
	return info, nil
}

// A capacity source that is deleted and made again starts its sequences anew,
// so a mirror that kept the old ones would drop its messages. The leader of the
// source's region makes it again with a new generation; the leader of every
// region that mirrors it sees the new generation, makes its mirror again and
// records the new generation, and the mirror holds the first message of the
// new source as sequence 1. A mirror that lost its record of the generation
// records it again and stays as it is.
func TestFederation_GenerationRecreatesMirror(t *testing.T) {
	regions := []string{"eu", "us"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	eu, us := servers["eu"], servers["us"]
	waitFederationStreams(t, servers, js, "eu", regions)

	name := bus.FederationCapacityStream("us")
	subject := bus.FederationCapacitySubject("us")

	// The source has a generation, and eu's mirror records it.
	meta, err := federationStreamMeta(ctx, js["us"], name)
	must.NoError(t, err)
	first := meta[bus.MetaFederationGeneration]
	must.NotEq(t, "", first, must.Sprintf("%s in us has no generation", name))
	waitFederation(t, func() error {
		_, err := federationMirrorGeneration(ctx, js["eu"], "eu", name, first)
		return err
	})

	// Three reports of us; eu's mirror reaches the sequence 3.
	for i := 1; i <= 3; i++ {
		ack, err := js["us"].Publish(ctx, subject, []byte("old "+strconv.Itoa(i)))
		must.NoError(t, err)
		must.Eq(t, uint64(i), ack.Sequence)
	}
	waitFederation(t, func() error {
		state, _, err := federationStreamState(ctx, js["eu"], name)
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		if state.LastSeq != 3 {
			return fmt.Errorf("eu: %s has last sequence %d, want 3", name, state.LastSeq)
		}
		return nil
	})
	_, created, err := federationStreamState(ctx, js["eu"], name)
	must.NoError(t, err)

	// The record of the generation is lost: eu's leader records it again,
	// and the mirror stays, with its sequences.
	must.NoError(t, updateFederationStream(ctx, js["eu"], name, func(c *jetstream.StreamConfig) {
		delete(c.Metadata, bus.MetaFederationSourceGeneration)
	}))
	waitFederation(t, func() error {
		eu.signalFederationReconcile()
		info, err := federationMirrorGeneration(ctx, js["eu"], "eu", name, first)
		if err != nil {
			return err
		}
		if !info.Created.Equal(created) || info.State.LastSeq != 3 {
			return fmt.Errorf("eu: %s was created %v with last sequence %d, want %v and 3",
				name, info.Created, info.State.LastSeq, created)
		}
		return nil
	})

	// The source is deleted; the leader of us makes it again with a new
	// generation, and its first report has the sequence 1.
	must.NoError(t, js["us"].DeleteStream(ctx, name))
	var second string
	waitFederation(t, func() error {
		us.signalFederationReconcile()
		meta, err := federationStreamMeta(ctx, js["us"], name)
		if err != nil {
			return fmt.Errorf("us: %s: %w", name, err)
		}
		second = meta[bus.MetaFederationGeneration]
		if second == "" || second == first {
			return fmt.Errorf("us: %s has the generation %q, want a new one (old %q)", name, second, first)
		}
		return nil
	})
	ack, err := js["us"].Publish(ctx, subject, []byte("new"))
	must.NoError(t, err)
	must.Eq(t, uint64(1), ack.Sequence)

	// eu's mirror is made again, records the new generation, and holds the
	// new report as sequence 1; it is a mirror of the domain of us, without
	// subjects and with the replicas of the bus.
	waitFederation(t, func() error {
		eu.signalFederationReconcile()
		info, err := federationMirrorGeneration(ctx, js["eu"], "eu", name, second)
		if err != nil {
			return err
		}
		if !info.Created.After(created) {
			return fmt.Errorf("eu: %s was created %v, want a new mirror (old %v)", name, info.Created, created)
		}
		if info.State.FirstSeq != 1 || info.State.LastSeq != 1 {
			return fmt.Errorf("eu: %s holds the sequences %d to %d, want 1 to 1", name, info.State.FirstSeq, info.State.LastSeq)
		}
		stream, err := js["eu"].Stream(ctx, name)
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		msg, err := stream.GetLastMsgForSubject(ctx, subject)
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		if msg.Sequence != 1 || string(msg.Data) != "new" {
			return fmt.Errorf("eu: the last report of us is %d %q, want 1 %q", msg.Sequence, msg.Data, "new")
		}
		return checkFederationStreams(ctx, eu, js["eu"], "eu", regions)
	})
	// The new mirror holds what the source holds, every message of it: its
	// durable was reset to the start before the mirror was made.
	must.NoError(t, mirrorEqualsSource(ctx, js["us"], js["eu"], name))
	sourceState, _, err := federationStreamState(ctx, js["us"], name)
	must.NoError(t, err)
	mirrorState, _, err := federationStreamState(ctx, js["eu"], name)
	must.NoError(t, err)
	must.Eq(t, sourceState.Msgs, mirrorState.Msgs)

	// Further passes leave the new mirror as it is (the loop runs every
	// second).
	_, recreated, err := federationStreamState(ctx, js["eu"], name)
	must.NoError(t, err)
	eu.signalFederationReconcile()
	time.Sleep(3 * time.Second)
	info, err := federationMirrorGeneration(ctx, js["eu"], "eu", name, second)
	must.NoError(t, err)
	must.True(t, info.Created.Equal(recreated), must.Sprintf("eu's mirror was made again: %v, then %v", recreated, info.Created))
	must.Eq(t, uint64(1), info.State.LastSeq)
}

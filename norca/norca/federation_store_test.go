// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"encoding/json"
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
// joined in Serf.
func startFederationJoiner(t *testing.T, p *federationPKI, region string, fed *config.FederationConfig) *Server {
	t.Helper()
	enable := enableFederation(t, fed.Copy())
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.ACLEnabled = true
		c.BootstrapExpect = 0
		c.Region = region
		c.AuthoritativeRegion = region
		c.TLSConfig = p.agentTLS("server." + region + ".norca")
	})
	t.Cleanup(cleanup)
	return s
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
			if mirror != federationMirrorOK(info, spec) || (!mirror && info.Config.Mirror != nil) {
				return fmt.Errorf("us: %s has the mirror %+v, want a mirror: %v", name, info.Config.Mirror, mirror)
			}
		}
		// Every server of us holds its own link (spec 3.1); eu takes both.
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

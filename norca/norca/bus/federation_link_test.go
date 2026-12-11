// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// The durable of a pair has the same configuration on every stream kind.
func TestFederationDurableConfig(t *testing.T) {
	t.Parallel()

	streams := []string{
		FederationPackagesStream,
		FederationConfigStream,
		FederationCapacityStream("eu"),
		FederationRegistryStream("eu"),
	}
	for _, stream := range streams {
		t.Run(stream, func(t *testing.T) {
			cfg := FederationDurableConfig("eu", "us", stream)
			must.Eq(t, "FEDM_eu_us", cfg.Durable)
			must.Eq(t, "FEDM_eu_us", cfg.Name)
			must.Eq(t, "_NORCA_FEDD.eu.us."+stream, cfg.DeliverSubject)
			must.Eq(t, FederationDeliverSubject("eu", "us", stream), cfg.DeliverSubject)
			must.Eq(t, jetstream.DeliverAllPolicy, cfg.DeliverPolicy)
			must.Eq(t, jetstream.AckFlowControlPolicy, cfg.AckPolicy)
			must.True(t, cfg.FlowControl)
			must.Eq(t, time.Second, cfg.IdleHeartbeat)
			must.Eq(t, time.Duration(0), cfg.AckWait)
			must.Eq(t, -1, cfg.MaxDeliver)
			must.Eq(t, 1000, cfg.MaxAckPending)
			must.Eq(t, FederationDurableMaxAckPending, cfg.MaxAckPending)
			must.Eq(t, uint64(0), cfg.OptStartSeq)
			must.Nil(t, cfg.OptStartTime)
			must.Eq(t, "", cfg.FilterSubject)
			must.Len(t, 0, cfg.FilterSubjects)
			must.Len(t, 0, cfg.BackOff)
			must.Eq(t, time.Duration(0), cfg.InactiveThreshold)
			must.Eq(t, 0, cfg.Replicas)
			must.False(t, FederationDurableDiffers(cfg, cfg))
		})
	}
}

func TestFederationDurableDiffers(t *testing.T) {
	t.Parallel()

	want := FederationDurableConfig("eu", "us", FederationConfigStream)
	must.False(t, FederationDurableDiffers(want, want))
	must.Len(t, 0, FederationDurableDiff(want, want))

	// The server fills in what the source leaves out: that is no difference.
	filled := want
	filled.Replicas = 3
	filled.ReplayPolicy = jetstream.ReplayInstantPolicy
	filled.Description = "set by hand"
	must.False(t, FederationDurableDiffers(filled, want), must.Sprint("replicas 3 against 0"))
	must.Len(t, 0, FederationDurableDiff(filled, want))

	// Each row changes one field; the diff names it by its key in the
	// server's configuration.
	for _, tt := range []struct {
		name  string
		field string
		edit  func(c *jetstream.ConsumerConfig)
	}{
		{"deliver subject", "deliver_subject", func(c *jetstream.ConsumerConfig) {
			c.DeliverSubject = FederationDeliverSubject("eu", "ap", FederationConfigStream)
		}},
		{"deliver new", "deliver_policy", func(c *jetstream.ConsumerConfig) { c.DeliverPolicy = jetstream.DeliverNewPolicy }},
		{"start sequence", "opt_start_seq", func(c *jetstream.ConsumerConfig) { c.OptStartSeq = 5 }},
		{"ack explicit", "ack_policy", func(c *jetstream.ConsumerConfig) { c.AckPolicy = jetstream.AckExplicitPolicy }},
		{"no flow control", "flow_control", func(c *jetstream.ConsumerConfig) { c.FlowControl = false }},
		{"heartbeat", "idle_heartbeat", func(c *jetstream.ConsumerConfig) { c.IdleHeartbeat = 5 * time.Second }},
		{"ack wait", "ack_wait", func(c *jetstream.ConsumerConfig) { c.AckWait = 30 * time.Second }},
		{"max deliver 5", "max_deliver", func(c *jetstream.ConsumerConfig) { c.MaxDeliver = 5 }},
		{"max ack pending 10", "max_ack_pending", func(c *jetstream.ConsumerConfig) { c.MaxAckPending = 10 }},
		{"filter subject", "filter_subject", func(c *jetstream.ConsumerConfig) { c.FilterSubject = "$KV.fed-config.current" }},
		{"filter subjects", "filter_subjects", func(c *jetstream.ConsumerConfig) {
			c.FilterSubjects = []string{"$KV.fed-config.current"}
		}},
		{"back-off", "backoff", func(c *jetstream.ConsumerConfig) { c.BackOff = []time.Duration{time.Second} }},
		// The server deletes a durable that is idle past its threshold: an
		// outage of the destination region must not delete it.
		{"inactive threshold", "inactive_threshold", func(c *jetstream.ConsumerConfig) { c.InactiveThreshold = time.Hour }},
		// A headers-only durable delivers messages without their bodies,
		// which the mirror would store as they come.
		{"headers only", "headers_only", func(c *jetstream.ConsumerConfig) { c.HeadersOnly = true }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			have := FederationDurableConfig("eu", "us", FederationConfigStream)
			tt.edit(&have)
			must.True(t, FederationDurableDiffers(have, want))
			must.Eq(t, []string{tt.field}, FederationDurableDiff(have, want))
		})
	}

	t.Run("replicas the source sets", func(t *testing.T) {
		r3 := want
		r3.Replicas = 3
		must.True(t, FederationDurableDiffers(want, r3), must.Sprint("replicas 0 against 3"))
		must.Eq(t, []string{"num_replicas"}, FederationDurableDiff(want, r3))
		must.False(t, FederationDurableDiffers(r3, r3))
	})

	t.Run("several fields, in a fixed order", func(t *testing.T) {
		have := want
		have.AckPolicy = jetstream.AckExplicitPolicy
		have.DeliverSubject = "_NORCA_FEDD.eu.us.wrong"
		must.Eq(t, []string{"deliver_subject", "ack_policy"}, FederationDurableDiff(have, want))
	})
}

// federationPairOrder orders pairs by source, destination and stream.
func federationPairOrder(a, b FederationPair) int {
	return cmp.Or(cmp.Compare(a.Src, b.Src), cmp.Compare(a.Dst, b.Dst), cmp.Compare(a.Stream, b.Stream))
}

func TestFederationLinkPlan_Pairs(t *testing.T) {
	t.Parallel()

	pairs := NewFederationLinkPlan([]string{"eu", "us", "ap"}).Pairs()
	must.Len(t, 24, pairs)
	must.True(t, slices.IsSortedFunc(pairs, federationPairOrder))

	perPair := map[[2]string]int{}
	for _, p := range pairs {
		must.NotEq(t, p.Src, p.Dst)
		must.SliceContains(t, []string{
			FederationPackagesStream,
			FederationConfigStream,
			FederationCapacityStream(p.Src),
			FederationRegistryStream(p.Src),
		}, p.Stream, must.Sprintf("pair %s %s", p.Src, p.Dst))
		perPair[[2]string{p.Src, p.Dst}]++
	}
	must.MapLen(t, 6, perPair)
	for k, n := range perPair {
		must.Eq(t, 4, n, must.Sprintf("pair %v", k))
	}

	find := func(src, dst, stream string) FederationPair {
		t.Helper()
		i := slices.IndexFunc(pairs, func(p FederationPair) bool {
			return p.Src == src && p.Dst == dst && p.Stream == stream
		})
		must.NonNegative(t, i, must.Sprintf("pair %s %s %s", src, dst, stream))
		return pairs[i]
	}
	must.Eq(t, FederationPair{
		Src:        "ap",
		Dst:        "us",
		Stream:     "FED_REGISTRY_ap",
		Reset:      "$JS.fed-ap.API.CONSUMER.RESET.FED_REGISTRY_ap.FEDM_ap_us",
		LocalReset: "$JS.API.CONSUMER.RESET.FED_REGISTRY_ap.FEDM_ap_us",
		FC:         "$JS.FC.FED_REGISTRY_ap.FEDM_ap_us.*",
		Deliver:    "_NORCA_FEDD.ap.us.FED_REGISTRY_ap",
		Info:       "$JS.fed-ap.API.STREAM.INFO.FED_REGISTRY_ap",
		LocalInfo:  "$JS.API.STREAM.INFO.FED_REGISTRY_ap",
	}, find("ap", "us", "FED_REGISTRY_ap"))
	kv := find("eu", "us", "KV_fed-config")
	must.Eq(t, "$JS.fed-eu.API.STREAM.INFO.KV_fed-config", kv.Info)
	must.Eq(t, "$JS.fed-eu.API.CONSUMER.RESET.KV_fed-config.FEDM_eu_us", kv.Reset)
	must.Eq(t, "_NORCA_FEDD.eu.us.KV_fed-config", kv.Deliver)

	// The regions are sorted and deduplicated.
	must.Eq(t, pairs, NewFederationLinkPlan([]string{"ap", "eu", "us", "eu"}).Pairs())

	// One region has no pair.
	must.Len(t, 0, NewFederationLinkPlan([]string{"eu"}).Pairs())
}

func TestFederationLinkPlan_Grant(t *testing.T) {
	t.Parallel()

	g := NewFederationLinkPlan([]string{"eu", "us", "ap"}).Grant("us")
	must.Eq(t, KindFederation, g.Kind)
	must.Eq(t, "us", g.Name)
	must.Eq(t, FederationLinkAccountName, g.Account)
	must.Eq(t, "FEDLINK", g.Account)
	must.False(t, g.All)
	must.Eq(t, "", g.Inbox)

	for _, s := range []string{
		"$JS.fed-eu.API.CONSUMER.RESET.KV_fed-config.FEDM_eu_us",
		"$JS.fed-ap.API.STREAM.INFO.FED_CAPACITY_ap",
		"$JS.FC.OBJ_fed-packages.FEDM_eu_us.*",
		"_NORCA_FEDD.us.>",
		"_R_.>",
	} {
		must.SliceContains(t, g.Publish, s)
	}
	for _, s := range []string{
		"$JS.fed-us.API.>",
		"_NORCA_FEDD.*.us.>",
		"$JS.FC.KV_fed-config.FEDM_us_ap.*",
		"_R_.>",
	} {
		must.SliceContains(t, g.Subscribe, s)
	}
	// The durables of the other pairs are not the peer's.
	for _, list := range [][]string{g.Publish, g.Subscribe} {
		must.SliceNotContains(t, list, "$JS.fed-eu.API.CONSUMER.RESET.KV_fed-config.FEDM_eu_ap")
		must.SliceNotContains(t, list, "$JS.FC.KV_fed-config.FEDM_eu_ap.*")
		for _, s := range list {
			for _, gone := range []string{"CREATE", "DELETE", "$JS.M", "$JSC.R", "_NORCA_FED_INBOX"} {
				must.StrNotContains(t, s, gone)
			}
		}
		must.True(t, slices.IsSorted(list))
	}
	// Publish: the 8 streams of the two other regions, each with a reset, an
	// info read and the flow-control answers, plus the peer's deliveries and
	// the replies: 26.
	must.Len(t, 26, g.Publish)
	// Subscribe: 8 flow-control answers of the peer's own streams, plus its
	// domain, its deliveries and the replies: 11.
	must.Len(t, 11, g.Subscribe)

	must.Eq(t, FederationLinkDeny(), g.PublishDeny)
	must.Eq(t, FederationLinkDeny(), g.SubscribeDeny)

	must.True(t, g.Equal(NewFederationLinkPlan([]string{"ap", "eu", "us"}).Grant("us")))
	must.False(t, g.Equal(NewFederationLinkPlan([]string{"eu", "us"}).Grant("us")))
}

func TestFederationLinkPlan_Accounts(t *testing.T) {
	t.Parallel()

	a := NewFederationLinkPlan([]string{"eu", "us", "ap"}).Accounts("eu")

	// The sources of eu, for two other regions: a reset and a flow control
	// per durable, one info read per stream.
	must.Len(t, 8+8+4, a.ServiceExports)
	must.SliceContains(t, a.ServiceExports, "$JS.API.CONSUMER.RESET.KV_fed-config.FEDM_eu_us")
	must.SliceContains(t, a.ServiceExports, "$JS.FC.FED_CAPACITY_eu.FEDM_eu_ap.*")
	must.SliceContains(t, a.ServiceExports, "$JS.API.STREAM.INFO.OBJ_fed-packages")
	must.Len(t, 8, a.StreamExports)
	must.SliceContains(t, a.StreamExports, "_NORCA_FEDD.eu.ap.FED_REGISTRY_eu")

	// The mirrors in eu of the two other regions: a reset, a flow control
	// and an info read per durable.
	must.Len(t, 8+8+8, a.ServiceImports)
	must.SliceContains(t, a.ServiceImports, "$JS.fed-us.API.CONSUMER.RESET.FED_CAPACITY_us.FEDM_us_eu")
	must.SliceContains(t, a.ServiceImports, "$JS.FC.KV_fed-config.FEDM_ap_eu.*")
	must.SliceContains(t, a.ServiceImports, "$JS.fed-ap.API.STREAM.INFO.KV_fed-config")
	must.Len(t, 8, a.StreamImports)
	must.SliceContains(t, a.StreamImports, "_NORCA_FEDD.us.eu.OBJ_fed-packages")

	for _, list := range [][]string{a.ServiceExports, a.StreamExports, a.ServiceImports, a.StreamImports} {
		must.True(t, slices.IsSorted(list))
		must.Eq(t, len(list), len(slices.Compact(slices.Clone(list))))
	}

	// The same entries for the same set of regions; none for one region.
	must.Eq(t, a, NewFederationLinkPlan([]string{"us", "ap", "eu", "us"}).Accounts("eu"))
	one := NewFederationLinkPlan([]string{"eu"}).Accounts("eu")
	must.Len(t, 0, one.ServiceExports)
	must.Len(t, 0, one.ServiceImports)
}

// Every subject a link carries for a pair is in the grants of both ends and
// in the accounts of both regions, and in no grant of another region: one
// missing subject closes the whole link, one extra hands a region the
// traffic of another pair.
func TestFederationLinkPlan_Complete(t *testing.T) {
	t.Parallel()

	regions := []string{"eu", "us", "ap"}
	plan := NewFederationLinkPlan(regions)
	grants := map[string]*Grant{}
	accounts := map[string]FederationLinkAccounts{}
	for _, r := range regions {
		grants[r] = plan.Grant(r)
		accounts[r] = plan.Accounts(r)
	}

	// covered reports whether an entry of the list matches the subject; a
	// subject with a wildcard last token is sampled with x1.
	covered := func(list []string, subject string) bool {
		if s, ok := strings.CutSuffix(subject, ".*"); ok {
			subject = s + ".x1"
		}
		return slices.ContainsFunc(list, func(filter string) bool {
			return natsserver.SubjectMatchesFilter(subject, filter)
		})
	}

	for _, p := range plan.Pairs() {
		pair := fmt.Sprintf("%s to %s, %s", p.Src, p.Dst, p.Stream)

		// The requests and answers of the mirror go from Dst to Src.
		for _, req := range []struct{ what, remote, local string }{
			{"reset", p.Reset, p.LocalReset},
			{"flow control", p.FC, p.FC},
			{"info", p.Info, p.LocalInfo},
		} {
			must.True(t, covered(grants[p.Dst].Publish, req.remote), must.Sprintf("%s: %s publish of %s", pair, req.what, p.Dst))
			must.True(t, covered(grants[p.Src].Subscribe, req.remote), must.Sprintf("%s: %s subscribe of %s", pair, req.what, p.Src))
			must.True(t, covered(accounts[p.Src].ServiceExports, req.local), must.Sprintf("%s: %s export of %s", pair, req.what, p.Src))
			must.True(t, covered(accounts[p.Dst].ServiceImports, req.remote), must.Sprintf("%s: %s import of %s", pair, req.what, p.Dst))
		}

		// The deliveries go from Src to Dst.
		must.True(t, covered(grants[p.Src].Publish, p.Deliver), must.Sprintf("%s: delivery publish of %s", pair, p.Src))
		must.True(t, covered(grants[p.Dst].Subscribe, p.Deliver), must.Sprintf("%s: delivery subscribe of %s", pair, p.Dst))
		must.True(t, covered(accounts[p.Src].StreamExports, p.Deliver), must.Sprintf("%s: delivery export of %s", pair, p.Src))
		must.True(t, covered(accounts[p.Dst].StreamImports, p.Deliver), must.Sprintf("%s: delivery import of %s", pair, p.Dst))

		// No other region may answer for Dst or read its deliveries.
		for _, other := range regions {
			if other == p.Dst {
				continue
			}
			must.False(t, covered(grants[other].Publish, p.FC), must.Sprintf("%s: flow control publish of %s", pair, other))
			must.False(t, covered(grants[other].Publish, p.Reset), must.Sprintf("%s: reset publish of %s", pair, other))
			must.False(t, covered(grants[other].Subscribe, p.Deliver), must.Sprintf("%s: delivery subscribe of %s", pair, other))
		}
	}

	// The answers of the service imports come back on _R_ subjects.
	for r, g := range grants {
		must.True(t, covered(g.Publish, "_R_.x1"), must.Sprintf("replies publish of %s", r))
		must.True(t, covered(g.Subscribe, "_R_.x1"), must.Sprintf("replies subscribe of %s", r))
	}
}

func TestFederationLinkMappings(t *testing.T) {
	t.Parallel()

	must.Eq(t, map[string]string{
		"$JS.fed-us.API.CONSUMER.>": "$JS.API.CONSUMER.>",
		"$JS.fed-us.API.STREAM.>":   "$JS.API.STREAM.>",
	}, FederationLinkMappings("us"))
}

func TestFederationRemote_Equal(t *testing.T) {
	t.Parallel()

	base := func() *FederationRemote {
		return &FederationRemote{
			Origin:        "eu",
			URLs:          []string{"us@10.0.0.1:4652", "us@10.0.0.2:4652"},
			TLS:           &tls.Config{MinVersion: tls.VersionTLS12},
			TLSGeneration: 3,
		}
	}
	tests := []struct {
		name   string
		change func(r *FederationRemote)
		equal  bool
	}{
		{name: "same", change: func(*FederationRemote) {}, equal: true},
		{
			name:   "URLs in another order",
			change: func(r *FederationRemote) { r.URLs = []string{"us@10.0.0.2:4652", "us@10.0.0.1:4652"} },
			equal:  true,
		},
		{
			name:   "a new TLS configuration of the same generation",
			change: func(r *FederationRemote) { r.TLS = &tls.Config{MinVersion: tls.VersionTLS12} },
			equal:  true,
		},
		{
			name:   "another URL",
			change: func(r *FederationRemote) { r.URLs = []string{"us@10.0.0.1:4652", "us@10.0.0.3:4652"} },
		},
		{
			name:   "a URL less",
			change: func(r *FederationRemote) { r.URLs = r.URLs[:1] },
		},
		{name: "another origin", change: func(r *FederationRemote) { r.Origin = "ap" }},
		{name: "another TLS generation", change: func(r *FederationRemote) { r.TLSGeneration = 4 }},
		{name: "no remote", change: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var other *FederationRemote
			if tt.change != nil {
				other = base()
				tt.change(other)
			}
			must.Eq(t, tt.equal, base().Equal(other))
			must.Eq(t, tt.equal, other.Equal(base()))
		})
	}

	var none *FederationRemote
	must.True(t, none.Equal(nil))
}

// SameURLs compares the URLs only, in any order and each once, as the remote
// of the bus keeps them.
func TestFederationRemote_SameURLs(t *testing.T) {
	t.Parallel()

	r := &FederationRemote{Origin: "eu", URLs: []string{"10.0.0.2:4652", "10.0.0.1:4652"}, TLSGeneration: 1}
	must.True(t, r.SameURLs(&FederationRemote{
		Origin:        "ap",
		URLs:          []string{"10.0.0.1:4652", "10.0.0.2:4652", "10.0.0.1:4652"},
		TLSGeneration: 2,
	}))
	must.True(t, r.SameURLs(r.clone()))
	must.False(t, r.SameURLs(&FederationRemote{Origin: "eu", URLs: []string{"10.0.0.1:4652"}, TLSGeneration: 1}))
	must.False(t, r.SameURLs(nil))
	var none *FederationRemote
	must.False(t, none.SameURLs(r))
	must.True(t, none.SameURLs(nil))
}

// The logs and errors of the remote show its URLs without the user.
func TestFederationRemote_URLsWithoutUser(t *testing.T) {
	t.Parallel()

	must.Eq(t, []string{"10.0.0.1:4652", "10.0.0.2:4652"},
		urlsWithoutUser([]string{"us@10.0.0.2:4652", "10.0.0.1:4652"}))

	r := &FederationRemote{Origin: "eu", URLs: []string{"secret-us@10.0.0.1"}}
	_, err := r.leafRemote()
	must.Error(t, err)
	must.StrNotContains(t, err.Error(), "secret-us")
	must.StrContains(t, err.Error(), "10.0.0.1")

	r.URLs = []string{"secret-us@10.0.0.1:bad port"}
	_, err = r.leafRemote()
	must.Error(t, err)
	must.StrNotContains(t, err.Error(), "secret-us")

	// NATS gets the URLs as they are.
	r.URLs = []string{"us@10.0.0.1:4652"}
	remote, err := r.leafRemote()
	must.NoError(t, err)
	must.Eq(t, "us", remote.URLs[0].User.Username())
}

// federationLinkTimeout bounds the waits for a link, a path through the hub
// and a mirror. They take a second or two; a consumer create of a mirror
// that got lost waits 30 s in NATS before it is sent again.
const federationLinkTimeout = 90 * time.Second

// eventually calls check every 100 ms until it returns nil, and fails the
// test with its last error after timeout.
func eventually(t *testing.T, timeout time.Duration, check func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// federationAuthz grants a federation link to a connection whose token is a
// region of the list, as the server does for the region of the certificate
// of the peer, and refuses everything else. It grants a client the link
// too: the bus must refuse it.
type federationAuthz struct {
	regions []string
}

func (a federationAuthz) authorize(c Credentials) (*Grant, error) {
	if !slices.Contains(a.regions, c.Token) {
		return nil, errors.New("unknown credentials")
	}
	return FederationLinkGrant(c.Token, a.regions), nil
}

var federationLinkRegions = []string{"eu", "us", "ap"}

// federationTree is a federation of three standalone buses: eu is the hub,
// us and ap dial it. Every region has the source of its capacity stream, and
// every region reaches the capacity stream of every other one.
type federationTree struct {
	eu, us, ap *Server
	// hubAddr is the address of the leaf listener of eu.
	hubAddr string
	// logs are the logs of the buses at warning level and above, by region.
	logs map[string]*logBuffer
}

func (f *federationTree) servers() map[string]*Server {
	return map[string]*Server{"eu": f.eu, "us": f.us, "ap": f.ap}
}

// remote is the remote of a spoke region to the hub.
func (f *federationTree) remote(region string) *FederationRemote {
	return &FederationRemote{Origin: "eu", URLs: []string{region + "@" + f.hubAddr}}
}

func startFederationTree(t *testing.T) *federationTree {
	t.Helper()
	return startFederationTreeLists(t, nil)
}

// startFederationTreeLists starts the tree where the regions in lists have
// their own list of regions instead of the three of federationLinkRegions.
func startFederationTreeLists(t *testing.T, lists map[string][]string) *federationTree {
	t.Helper()
	authz := federationAuthz{regions: federationLinkRegions}
	config := func(name, region string) *Config {
		c := federationTestConfig(t, name, region)
		c.FederationRegions = federationLinkRegions
		if list, ok := lists[region]; ok {
			c.FederationRegions = list
		}
		return c
	}
	logs := map[string]*logBuffer{}
	start := func(c *Config) *Server {
		logs[c.Region] = &logBuffer{}
		s, err := New(c, hclog.New(&hclog.LoggerOptions{Level: hclog.Warn, Output: logs[c.Region]}), authz.authorize)
		must.NoError(t, err)
		t.Cleanup(s.Shutdown)
		return s
	}
	hub := config("eu1", "eu")
	tree := &federationTree{
		eu:      start(hub),
		us:      start(config("us1", "us")),
		ap:      start(config("ap1", "ap")),
		hubAddr: net.JoinHostPort(hub.BindAddr, strconv.Itoa(hub.LeafNodes.Port)),
		logs:    logs,
	}
	for _, s := range tree.servers() {
		waitJetStream(t, s)
	}
	for _, region := range []string{"us", "ap"} {
		must.NoError(t, tree.servers()[region].SetFederationRemote(tree.remote(region)))
	}
	waitFederationLeafs(t, tree.eu, 2)
	waitFederationLeafs(t, tree.us, 1)
	waitFederationLeafs(t, tree.ap, 1)

	for region, s := range tree.servers() {
		_, js := federationJetStream(t, s)
		createStream(t, js, federationSpec(t, "eu", FederationCapacityStream(region)).SourceConfig(1))
	}
	for from, s := range tree.servers() {
		fc, _ := federationJetStream(t, s)
		for _, to := range federationLinkRegions {
			list, ok := lists[from]
			if !ok {
				list = federationLinkRegions
			}
			if to != from && slices.Contains(list, to) {
				waitReachable(t, fc, to)
			}
		}
	}
	return tree
}

// waitFederationLeafs waits until the server has n leaf connections in the
// account FEDLINK.
func waitFederationLeafs(t *testing.T, s *Server, n int) {
	t.Helper()
	eventually(t, federationLinkTimeout, func() error {
		leafz, err := s.server().Leafz(&natsserver.LeafzOptions{Account: FederationLinkAccountName})
		if err != nil {
			return err
		}
		if len(leafz.Leafs) != n {
			return fmt.Errorf("%s: %d FEDLINK leaf connections, want %d", s.config.ServerName, len(leafz.Leafs), n)
		}
		return nil
	})
}

// federationLeafID is the ID of the leaf connection of the server in the
// account FEDLINK whose other end is the named server.
func federationLeafID(t *testing.T, s *Server, peer string) uint64 {
	t.Helper()
	leafz, err := s.server().Leafz(&natsserver.LeafzOptions{Account: FederationLinkAccountName})
	must.NoError(t, err)
	for _, l := range leafz.Leafs {
		if l.Name == peer {
			return l.ID
		}
	}
	t.Fatalf("%s has no FEDLINK leaf connection to %s", s.config.ServerName, peer)
	return 0
}

// federationMirror makes the mirror of spec in the region dstRegion: the
// durable of the pair on the source in src, as the source's region does,
// then the mirror in dst, which follows it.
func federationMirror(t *testing.T, src, dst jetstream.JetStream, spec FederationStreamSpec, dstRegion string) {
	t.Helper()
	_, err := src.CreatePushConsumer(t.Context(), spec.Name, FederationDurableConfig(spec.SourceRegion, dstRegion, spec.Name))
	must.NoError(t, err)
	createStream(t, dst, spec.MirrorConfig(dstRegion, 1))
}

func federationJetStream(t *testing.T, s *Server) (*nats.Conn, jetstream.JetStream) {
	t.Helper()
	nc, err := s.ConnectFederation()
	must.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	must.NoError(t, err)
	return nc, js
}

// federationSpec is the stream of the name in a federation of the three
// regions with the origin.
func federationSpec(t *testing.T, origin, name string) FederationStreamSpec {
	t.Helper()
	for _, spec := range FederationStreamSpecs(origin, federationLinkRegions) {
		if spec.Name == name {
			return spec
		}
	}
	t.Fatalf("no FEDERATION stream %s", name)
	return FederationStreamSpec{}
}

// streamInfoAnswer is the part of an answer of the JetStream API to a
// stream info request the tests look at.
type streamInfoAnswer struct {
	Config struct {
		Name string `json:"name"`
	} `json:"config"`
	Error *struct {
		Description string `json:"description"`
	} `json:"error"`
}

// streamInfoSubject is the stream info request of the capacity stream of
// the region, the read the links allow.
func streamInfoSubject(region string) string {
	return "$JS." + FederationDomain(region) + ".API.STREAM.INFO." + FederationCapacityStream(region)
}

// readCapacityInfo asks the capacity stream of the region for its info and
// returns the error of the request or of the answer.
func readCapacityInfo(fc *nats.Conn, region string) error {
	msg, err := fc.Request(streamInfoSubject(region), nil, 2*time.Second)
	if err != nil {
		return fmt.Errorf("stream info of %s: %w", FederationCapacityStream(region), err)
	}
	var answer streamInfoAnswer
	if err := json.Unmarshal(msg.Data, &answer); err != nil {
		return err
	}
	if answer.Error != nil {
		return errors.New(answer.Error.Description)
	}
	if answer.Config.Name != FederationCapacityStream(region) {
		return fmt.Errorf("stream info of %s answered for %q", FederationCapacityStream(region), answer.Config.Name)
	}
	return nil
}

// waitReachable waits until the federation connection fc reads the
// capacity stream of the region: the path to its domain is up.
func waitReachable(t *testing.T, fc *nats.Conn, region string) {
	t.Helper()
	eventually(t, federationLinkTimeout, func() error { return readCapacityInfo(fc, region) })
}

// waitLastSeq waits until the stream has the sequence as its last one.
func waitLastSeq(t *testing.T, js jetstream.JetStream, stream string, seq uint64) {
	t.Helper()
	eventually(t, federationLinkTimeout, func() error {
		info, err := streamInfo(t, js, stream)
		if err != nil {
			return err
		}
		if info.State.LastSeq != seq {
			return fmt.Errorf("%s: last sequence %d, want %d; mirror %+v", stream, info.State.LastSeq, seq, info.Mirror)
		}
		return nil
	})
}

func streamInfo(t *testing.T, js jetstream.JetStream, stream string) (*jetstream.StreamInfo, error) {
	t.Helper()
	st, err := js.Stream(t.Context(), stream)
	if err != nil {
		return nil, err
	}
	return st.Info(t.Context())
}

// mustNoAnswer sends a request on fc and checks that no answer comes within
// 2 s: the link refused it.
func mustNoAnswer(t *testing.T, fc *nats.Conn, subject string, data []byte) {
	t.Helper()
	msg, err := fc.Request(subject, data, 2*time.Second)
	if err == nil {
		t.Fatalf("%s was answered: %s", subject, msg.Data)
	}
	if !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, nats.ErrNoResponders) {
		t.Fatalf("%s: %v", subject, err)
	}
}

// A mirror of the origin's bucket in a spoke follows it over the link, with
// the sequences of the source.
func TestFederationLink_MirrorThroughHub(t *testing.T) {
	tree := startFederationTree(t)
	_, eujs := federationJetStream(t, tree.eu)
	_, usjs := federationJetStream(t, tree.us)

	spec := federationSpec(t, "eu", FederationConfigStream)
	createStream(t, eujs, spec.SourceConfig(1))
	_, err := eujs.Publish(t.Context(), "$KV.fed-config.other", []byte("first"))
	must.NoError(t, err)
	federationMirror(t, eujs, usjs, spec, "us")

	ack, err := eujs.Publish(t.Context(), "$KV.fed-config.current", []byte("pointer"))
	must.NoError(t, err)
	must.Eq(t, uint64(2), ack.Sequence)
	waitLastSeq(t, usjs, FederationConfigStream, ack.Sequence)

	st, err := usjs.Stream(t.Context(), FederationConfigStream)
	must.NoError(t, err)
	msg, err := st.GetLastMsgForSubject(t.Context(), "$KV.fed-config.current")
	must.NoError(t, err)
	must.Eq(t, ack.Sequence, msg.Sequence)
	must.Eq(t, "pointer", string(msg.Data))
}

// A mirror of one spoke's stream in another spoke goes through the hub: two
// links.
func TestFederationLink_SpokeToSpoke(t *testing.T) {
	tree := startFederationTree(t)
	_, apjs := federationJetStream(t, tree.ap)
	_, usjs := federationJetStream(t, tree.us)

	stream := FederationCapacityStream("ap")
	federationMirror(t, apjs, usjs, federationSpec(t, "eu", stream), "us")
	for i := range 3 {
		_, err := apjs.Publish(t.Context(), FederationCapacitySubject("ap"), []byte("capacity-"+strconv.Itoa(i+1)))
		must.NoError(t, err)
	}
	waitLastSeq(t, usjs, stream, 3)

	st, err := usjs.Stream(t.Context(), stream)
	must.NoError(t, err)
	msg, err := st.GetLastMsgForSubject(t.Context(), FederationCapacitySubject("ap"))
	must.NoError(t, err)
	must.Eq(t, "capacity-3", string(msg.Data))
}

// A reset for a pair the source's region does not list is not served: ap lists
// [eu ap], so its link does not carry the pair ap to us, while the stream info
// of ap is read by us as before. A link may answer such a request with
// JetStream error 10039 (not enabled) or not at all; the norca package takes
// both as no answer.
func TestFederationLink_UnlistedPairIsNotServed(t *testing.T) {
	tree := startFederationTreeLists(t, map[string][]string{"ap": {"eu", "ap"}})
	fc, _ := federationJetStream(t, tree.us)

	subject := "$JS." + FederationDomain("ap") + ".API.CONSUMER.RESET." +
		FederationCapacityStream("ap") + "." + FederationMirrorConsumer("ap", "us")
	// The link of ap does not serve the reset: the asker gets no answer (a
	// timeout, no responders) or error 10039, never a reset that worked.
	msg, err := fc.Request(subject, []byte(`{"seq":1}`), 3*time.Second)
	if err == nil {
		var answer struct {
			Error *struct {
				ErrCode int `json:"err_code"`
			} `json:"error"`
		}
		must.NoError(t, json.Unmarshal(msg.Data, &answer))
		must.NotNil(t, answer.Error, must.Sprintf("the reset was answered: %s", msg.Data))
		must.Eq(t, 10039, answer.Error.ErrCode)
	} else if !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, nats.ErrNoResponders) {
		t.Fatal(err)
	}

	must.NoError(t, readCapacityInfo(fc, "ap"))
}

// The grants and the accounts carry the plumbing towards the domain of every
// region of the list, not only the origin's: a bucket whose source is in a
// spoke is mirrored in the other spoke and in the hub, each following its
// own durable on the source.
func TestFederationLink_PlumbingTowardsEveryDomain(t *testing.T) {
	tree := startFederationTree(t)
	_, usjs := federationJetStream(t, tree.us)

	spec := federationSpec(t, "us", FederationConfigStream)
	must.Eq(t, "us", spec.SourceRegion)
	createStream(t, usjs, spec.SourceConfig(1))
	var mirrors []jetstream.JetStream
	for region, s := range map[string]*Server{"ap": tree.ap, "eu": tree.eu} {
		_, js := federationJetStream(t, s)
		federationMirror(t, usjs, js, spec, region)
		mirrors = append(mirrors, js)
	}
	st, err := usjs.Stream(t.Context(), FederationConfigStream)
	must.NoError(t, err)
	var durables []string
	for name := range st.ConsumerNames(t.Context()).Name() {
		durables = append(durables, name)
	}
	slices.Sort(durables)
	must.Eq(t, []string{"FEDM_us_ap", "FEDM_us_eu"}, durables)

	ack, err := usjs.Publish(t.Context(), "$KV.fed-config.current", []byte("pointer"))
	must.NoError(t, err)
	for _, js := range mirrors {
		waitLastSeq(t, js, FederationConfigStream, ack.Sequence)
	}
}

// The links carry the resets, flow control and deliveries of the durables,
// and the reads of the streams of the federation, and nothing else.
func TestFederationLink_Boundaries(t *testing.T) {
	tree := startFederationTree(t)
	_, eujs := federationJetStream(t, tree.eu)
	fc, usjs := federationJetStream(t, tree.us)
	eufc, _ := federationJetStream(t, tree.eu)

	packages := federationSpec(t, "eu", FederationPackagesStream)
	createStream(t, eujs, packages.SourceConfig(1))
	_, err := eujs.Publish(t.Context(), "$O.fed-packages.C.local", []byte("chunk"))
	must.NoError(t, err)
	createStream(t, eujs, jetstream.StreamConfig{Name: "NOTFED", Subjects: []string{"notfed.>"}})
	before, err := streamInfo(t, eujs, FederationPackagesStream)
	must.NoError(t, err)
	must.Eq(t, uint64(1), before.State.Msgs)

	// The positive control: an allowed read is answered.
	positive := streamInfoSubject("ap")
	must.NoError(t, readCapacityInfo(fc, "ap"))

	// No stream of another domain is deleted, updated or read, and no
	// consumer is made on a stream outside the grant.
	mustNoAnswer(t, fc, "$JS.fed-eu.API.STREAM.DELETE."+FederationPackagesStream, nil)
	update, err := json.Marshal(jetstream.StreamConfig{
		Name:     FederationPackagesStream,
		Subjects: []string{"$O.fed-packages.C.>", "$O.fed-packages.M.>", "stolen.>"},
		Storage:  jetstream.FileStorage,
	})
	must.NoError(t, err)
	mustNoAnswer(t, fc, "$JS.fed-eu.API.STREAM.UPDATE."+FederationPackagesStream, update)
	consumer, err := json.Marshal(map[string]any{
		"stream_name": "NOTFED",
		"config":      map[string]any{"ack_policy": "explicit"},
	})
	must.NoError(t, err)
	mustNoAnswer(t, fc, "$JS.fed-eu.API.CONSUMER.CREATE.NOTFED", consumer)
	mustNoAnswer(t, fc, "$JS.fed-eu.API.STREAM.INFO.NOTFED", nil)
	// The info of the packages is a read the links carry: every region
	// holds a copy, and checks its mirror against it.
	answer, err := fc.Request("$JS.fed-eu.API.STREAM.INFO."+FederationPackagesStream, nil, 2*time.Second)
	must.NoError(t, err)
	var packagesInfo streamInfoAnswer
	must.NoError(t, json.Unmarshal(answer.Data, &packagesInfo))
	must.Nil(t, packagesInfo.Error)
	must.Eq(t, FederationPackagesStream, packagesInfo.Config.Name)

	after, err := streamInfo(t, eujs, FederationPackagesStream)
	must.NoError(t, err)
	must.Eq(t, before.Config.Subjects, after.Config.Subjects)
	must.Eq(t, before.Config.Discard, after.Config.Discard)
	must.Eq(t, before.Config.AllowRollup, after.Config.AllowRollup)
	must.Eq(t, before.State.Msgs, after.State.Msgs)
	must.Eq(t, before.State.LastSeq, after.State.LastSeq)
	notfed, err := streamInfo(t, eujs, "NOTFED")
	must.NoError(t, err)
	must.Eq(t, 0, notfed.State.Consumers)
	// The same consumer request inside eu is answered: the link refused it.
	_, err = eufc.Request("$JS.fed-eu.API.CONSUMER.CREATE.NOTFED", consumer, 2*time.Second)
	must.NoError(t, err)
	notfed, err = streamInfo(t, eujs, "NOTFED")
	must.NoError(t, err)
	must.Eq(t, 1, notfed.State.Consumers)

	// Only an _R_ subject crosses a link: the allowed read with a reply
	// subject below _NORCA_INBOX gets its answer there, in us, as the service
	// import hands it back.
	inbox, err := fc.SubscribeSync(InternalInboxPrefix + ".test")
	must.NoError(t, err)
	must.NoError(t, fc.Flush())
	must.NoError(t, fc.PublishRequest(positive, InternalInboxPrefix+".test", nil))
	reply, err := inbox.NextMsg(2 * time.Second)
	must.NoError(t, err)
	var replyInfo streamInfoAnswer
	must.NoError(t, json.Unmarshal(reply.Data, &replyInfo))
	must.Eq(t, FederationCapacityStream("ap"), replyInfo.Config.Name)

	// A chunk published in us does not reach the object store of eu.
	must.NoError(t, fc.Publish("$O.fed-packages.C.x", []byte("forged")))
	must.NoError(t, fc.Flush())

	// A capacity report published in eu does not reach the source of us.
	usCapacity := FederationCapacityStream("us")
	_, err = usjs.Publish(t.Context(), FederationCapacitySubject("us"), []byte("local"))
	must.NoError(t, err)
	must.NoError(t, eufc.Publish(FederationCapacitySubject("us"), []byte("forged")))
	must.NoError(t, eufc.Flush())

	// A subscription of NORCA in us gets nothing published in NORCA of eu; a
	// publish in us shows the subscription works.
	usNorca, err := tree.us.Connect()
	must.NoError(t, err)
	defer usNorca.Close()
	all, err := usNorca.SubscribeSync(">")
	must.NoError(t, err)
	must.NoError(t, usNorca.Flush())
	euNorca, err := tree.eu.Connect()
	must.NoError(t, err)
	defer euNorca.Close()
	must.NoError(t, euNorca.Publish("boundary.probe", []byte("from eu")))
	must.NoError(t, euNorca.Flush())
	time.Sleep(time.Second)
	must.NoError(t, usNorca.Publish("boundary.probe", []byte("from us")))
	must.NoError(t, usNorca.Flush())
	var probes []string
	for {
		msg, err := all.NextMsg(time.Second)
		if errors.Is(err, nats.ErrTimeout) {
			break
		}
		must.NoError(t, err)
		if msg.Subject == "boundary.probe" {
			probes = append(probes, string(msg.Data))
		}
	}
	must.Eq(t, []string{"from us"}, probes)

	packagesNow, err := streamInfo(t, eujs, FederationPackagesStream)
	must.NoError(t, err)
	must.Eq(t, before.State.Msgs, packagesNow.State.Msgs)
	must.Eq(t, before.State.LastSeq, packagesNow.State.LastSeq)
	capacityNow, err := streamInfo(t, usjs, usCapacity)
	must.NoError(t, err)
	must.Eq(t, uint64(1), capacityNow.State.LastSeq)

	// A federation grant is for a leaf node only: a client that gets one is
	// refused.
	_, err = nats.Connect(tree.eu.ClientURL(), nats.Token("us"), nats.MaxReconnects(0))
	must.Error(t, err)
}

// An allowed read whose reply subject is a subject of a stream writes
// nothing into the region that answers, nor into a region it passes: the
// read crosses the links as a service import, which gives it an _R_ reply,
// and the answer reaches the chosen reply subject only back in the asking
// region.
func TestFederationLink_ReplySubjectWriteRefused(t *testing.T) {
	tree := startFederationTree(t)
	_, eujs := federationJetStream(t, tree.eu)
	_, apjs := federationJetStream(t, tree.ap)
	fc, usjs := federationJetStream(t, tree.us)

	createStream(t, eujs, federationSpec(t, "eu", FederationConfigStream).SourceConfig(1))
	createStream(t, eujs, federationSpec(t, "eu", FederationPackagesStream).SourceConfig(1))
	watched := []struct {
		region string
		js     jetstream.JetStream
		stream string
	}{
		{"eu", eujs, FederationConfigStream},
		{"eu", eujs, FederationPackagesStream},
		{"eu", eujs, FederationCapacityStream("eu")},
		{"ap", apjs, FederationCapacityStream("ap")},
		{"us", usjs, FederationCapacityStream("us")},
	}
	lastSeqs := func() map[string]uint64 {
		t.Helper()
		out := map[string]uint64{}
		for _, w := range watched {
			info, err := streamInfo(t, w.js, w.stream)
			must.NoError(t, err)
			out[w.region+"/"+w.stream] = info.State.LastSeq
		}
		return out
	}
	before := lastSeqs()

	replies := []string{
		"$KV." + FederationConfigBucket + ".current",
		"$O." + FederationPackagesBucket + ".M.x",
		FederationCapacitySubject("eu"),
	}
	for _, region := range []string{"eu", "ap"} {
		for _, reply := range replies {
			must.NoError(t, fc.PublishRequest(streamInfoSubject(region), reply, nil))
		}
	}
	must.NoError(t, fc.Flush())
	// The positive control: the same reads with an inbox are answered, so
	// the ones above went the same way.
	must.NoError(t, readCapacityInfo(fc, "eu"))
	must.NoError(t, readCapacityInfo(fc, "ap"))
	time.Sleep(2 * time.Second)

	must.Eq(t, before, lastSeqs())
}

// A reload of the hub's options keeps the links, and the mirrors keep
// following.
func TestFederationLink_HubReloadKeepsLinks(t *testing.T) {
	tree := startFederationTree(t)
	_, eujs := federationJetStream(t, tree.eu)
	_, usjs := federationJetStream(t, tree.us)

	spec := federationSpec(t, "eu", FederationConfigStream)
	createStream(t, eujs, spec.SourceConfig(1))
	federationMirror(t, eujs, usjs, spec, "us")
	ack, err := eujs.Publish(t.Context(), "$KV.fed-config.current", []byte("before"))
	must.NoError(t, err)
	waitLastSeq(t, usjs, FederationConfigStream, ack.Sequence)

	hubSide := federationLeafID(t, tree.eu, "us1")
	spokeSide := federationLeafID(t, tree.us, "eu1")
	// The bus stays standalone: the options are reloaded unchanged, as a
	// compaction of the reader accounts does.
	tree.eu.routesLock.Lock()
	err = tree.eu.reload(tree.eu.ns, tree.eu.opts.Clone())
	tree.eu.routesLock.Unlock()
	must.NoError(t, err)
	must.False(t, tree.eu.Clustered())

	must.Eq(t, hubSide, federationLeafID(t, tree.eu, "us1"))
	must.Eq(t, spokeSide, federationLeafID(t, tree.us, "eu1"))
	waitFederationLeafs(t, tree.eu, 2)

	// The reload reconnects the clients of eu, the federation connection of
	// the test too; the publish waits for that.
	var ack2 *jetstream.PubAck
	eventually(t, federationLinkTimeout, func() error {
		ack2, err = eujs.Publish(t.Context(), "$KV.fed-config.current", []byte("after"))
		return err
	})
	waitLastSeq(t, usjs, FederationConfigStream, ack2.Sequence)
}

// reloadUnchanged reloads the options of the bus unchanged, as a compaction
// of the reader accounts does; the bus stays standalone.
func reloadUnchanged(t *testing.T, s *Server) {
	t.Helper()
	s.routesLock.Lock()
	err := s.reload(s.ns, s.opts.Clone())
	s.routesLock.Unlock()
	must.NoError(t, err)
}

// A reload of the options of a server keeps the reads and the mirror setups
// that go into it: NATS replaces the mappings of every account with the
// configured ones on a reload, and FEDLINK has the mappings of its domain
// configured, which its imports are keyed on.
func TestFederationLink_ReloadKeepsMappings(t *testing.T) {
	tree := startFederationTree(t)
	_, eujs := federationJetStream(t, tree.eu)
	fc, usjs := federationJetStream(t, tree.us)

	spec := federationSpec(t, "eu", FederationConfigStream)
	createStream(t, eujs, spec.SourceConfig(1))
	for i := range 3 {
		_, err := eujs.Publish(t.Context(), "$KV.fed-config.k"+strconv.Itoa(i), []byte("value"))
		must.NoError(t, err)
	}
	federationMirror(t, eujs, usjs, spec, "us")
	waitLastSeq(t, usjs, FederationConfigStream, 3)
	hubSides := map[string]uint64{}
	for _, peer := range []string{"us1", "ap1"} {
		hubSides[peer] = federationLeafID(t, tree.eu, peer)
	}

	// ap, a spoke whose stream us reads through the hub, and eu, the hub
	// and the source of the mirror, reload their options.
	reloadUnchanged(t, tree.ap)
	reloadUnchanged(t, tree.eu)

	// us still reads the capacity of ap.
	eventually(t, federationLinkTimeout, func() error { return readCapacityInfo(fc, "ap") })

	// us makes its mirror again: it resets its durable on eu to 1 over the
	// link, then the new mirror holds every message.
	must.NoError(t, usjs.DeleteStream(t.Context(), FederationConfigStream))
	remote, err := jetstream.NewWithDomain(fc, FederationDomain("eu"))
	must.NoError(t, err)
	eventually(t, federationLinkTimeout, func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, err := remote.ResetConsumerToSequence(ctx, FederationConfigStream, FederationMirrorConsumer("eu", "us"), 1)
		return err
	})
	createStream(t, usjs, spec.MirrorConfig("us", 1))
	waitLastSeq(t, usjs, FederationConfigStream, 3)
	info, err := streamInfo(t, usjs, FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, uint64(3), info.State.Msgs)

	for peer, id := range hubSides {
		must.Eq(t, id, federationLeafID(t, tree.eu, peer), must.Sprintf("the link of %s", peer))
	}
}

// An object of 72 chunks arrives whole in both spokes, with no stall and no
// delivery repeated: the durable's flow control answers carry it with
// MaxAckPending 1000, and its ack floor reaches the end of the source.
func TestFederationLink_ObjectOfManyChunks(t *testing.T) {
	tree := startFederationTree(t)
	_, eujs := federationJetStream(t, tree.eu)
	ctx := t.Context()

	spec := federationSpec(t, "eu", FederationPackagesStream)
	createStream(t, eujs, spec.SourceConfig(1))
	mirrors := map[string]jetstream.JetStream{}
	for region, s := range map[string]*Server{"us": tree.us, "ap": tree.ap} {
		_, js := federationJetStream(t, s)
		federationMirror(t, eujs, js, spec, region)
		mirrors[region] = js
	}

	payload := make([]byte, 9<<20)
	_, err := rand.Read(payload)
	must.NoError(t, err)
	obs, err := eujs.ObjectStore(ctx, FederationPackagesBucket)
	must.NoError(t, err)
	object, err := obs.PutBytes(ctx, "big", payload)
	must.NoError(t, err)
	must.Eq(t, uint32(72), object.Chunks)

	for region, js := range mirrors {
		eventually(t, federationLinkTimeout, func() error {
			store, err := js.ObjectStore(ctx, FederationPackagesBucket)
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			got, err := store.GetBytes(ctx, "big")
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			if !bytes.Equal(payload, got) {
				return fmt.Errorf("%s: the object has %d bytes, not those of the source", region, len(got))
			}
			return nil
		})
	}

	source, err := streamInfo(t, eujs, FederationPackagesStream)
	must.NoError(t, err)
	var durable *jetstream.ConsumerInfo
	eventually(t, federationLinkTimeout, func() error {
		consumer, err := eujs.PushConsumer(ctx, FederationPackagesStream, FederationMirrorConsumer("eu", "us"))
		if err != nil {
			return err
		}
		durable, err = consumer.Info(ctx)
		if err != nil {
			return err
		}
		if durable.NumAckPending != 0 || durable.AckFloor.Stream != source.State.LastSeq {
			return fmt.Errorf("%d pending, ack floor %d, want 0 and %d",
				durable.NumAckPending, durable.AckFloor.Stream, source.State.LastSeq)
		}
		return nil
	})
	must.Eq(t, 0, durable.NumRedelivered)
	cfg := durable.Config
	must.Eq(t, time.Duration(0), cfg.AckWait)
	must.Eq(t, -1, cfg.MaxDeliver)
	must.Eq(t, 1000, cfg.MaxAckPending)
	must.Eq(t, jetstream.AckFlowControlPolicy, cfg.AckPolicy)
	must.Eq(t, jetstream.DeliverAllPolicy, cfg.DeliverPolicy)
	must.Eq(t, time.Second, cfg.IdleHeartbeat)
}

// numServiceImports counts the service imports of the account of the bus.
func numServiceImports(t *testing.T, s *Server, account string) int {
	t.Helper()
	acc, err := s.server().LookupAccount(account)
	must.NoError(t, err)
	return acc.NumServiceImports()
}

// The same set of regions changes nothing: no reload, so a client of the bus
// is not reconnected. A new set reloads the accounts and keeps the links;
// the new accounts stay through every later reload of the options and a
// restart of the bus clustered.
func TestFederation_SetRegionsUnchanged(t *testing.T) {
	tree := startFederationTree(t)

	kept, err := tree.eu.Connect()
	must.NoError(t, err)
	defer kept.Close()
	must.NoError(t, kept.Flush())
	before := numServiceImports(t, tree.eu, FederationAccountName)
	must.NoError(t, tree.eu.SetFederationRegions([]string{"us", "ap", "eu", "us"}))
	time.Sleep(time.Second)
	must.NoError(t, kept.Flush())
	must.Eq(t, uint64(0), kept.Stats().Reconnects)
	must.Eq(t, before, numServiceImports(t, tree.eu, FederationAccountName))

	// Without ap, eu mirrors the four streams of us only: 12 imports less.
	hubSide := federationLeafID(t, tree.eu, "us1")
	must.NoError(t, tree.eu.SetFederationRegions([]string{"eu", "us"}))
	must.Eq(t, before-12, numServiceImports(t, tree.eu, FederationAccountName))
	must.Eq(t, hubSide, federationLeafID(t, tree.eu, "us1"))
	waitFederationLeafs(t, tree.eu, 2)

	// The new accounts stay through a later reload of the options and a
	// restart of the bus clustered, on us: without ap, 12 imports less too.
	usBefore := numServiceImports(t, tree.us, FederationAccountName)
	must.NoError(t, tree.us.SetFederationRegions([]string{"eu", "us"}))
	must.Eq(t, usBefore-12, numServiceImports(t, tree.us, FederationAccountName))
	reloadUnchanged(t, tree.us)
	must.Eq(t, usBefore-12, numServiceImports(t, tree.us, FederationAccountName))

	must.NoError(t, tree.us.SetRoutes([]string{"127.0.0.1:1"}))
	must.True(t, tree.us.Clustered())
	restarted := numServiceImports(t, tree.us, FederationAccountName)
	must.NoError(t, tree.us.SetFederationRegions(federationLinkRegions))
	again := numServiceImports(t, tree.us, FederationAccountName)
	must.Eq(t, restarted+12, again, must.Sprint("the restarted bus had not the accounts of [eu us]"))
	must.NoError(t, tree.us.SetRoutes([]string{"127.0.0.1:1", "127.0.0.1:2"}))
	must.Eq(t, again, numServiceImports(t, tree.us, FederationAccountName))
}

// A spoke whose region list names a region the hub's grant of its link does
// not, as when a region-list change reaches the spoke before the hub, keeps
// its link. us starts with [eu us] and takes [eu us ap sa]: its new accounts
// import the flow control of its durables for ap, which the grant has, and
// for sa, which it has not. The spoke sends the hub the subscription of ap
// and none outside the grant the hub gave the link, so the hub closes nothing
// for a permission violation (which would hold the link back 30 s). The pair
// us to eu keeps working on the same link, and the new pair us to ap works.
func TestFederationLink_SpokeListAheadOfGrant(t *testing.T) {
	tree := startFederationTreeLists(t, map[string][]string{"us": {"eu", "us"}})
	_, usjs := federationJetStream(t, tree.us)
	_, eujs := federationJetStream(t, tree.eu)
	_, apjs := federationJetStream(t, tree.ap)
	spec := federationSpec(t, "eu", FederationCapacityStream("us"))
	federationMirror(t, usjs, eujs, spec, "eu")
	TestPublish(t, tree.us, usjs, FederationCapacitySubject("us"), []byte("before"), 1)
	waitLastSeq(t, eujs, spec.Name, 1)
	hubSide := federationLeafID(t, tree.eu, "us1")
	spokeSide := federationLeafID(t, tree.us, "eu1")

	// The flow control of a durable of us, as the account FEDLINK of a server
	// sees its interest: that of the spoke's own imports, that of the hub what
	// the spoke sent over the link.
	flowControl := func(dst string) string {
		return "$JS.FC." + spec.Name + "." + FederationMirrorConsumer("us", dst) + ".1"
	}
	interest := func(s *Server, subject string) bool {
		t.Helper()
		acc, err := s.server().LookupAccount(FederationLinkAccountName)
		must.NoError(t, err)
		return acc.SubscriptionInterest(subject)
	}
	must.True(t, interest(tree.eu, flowControl("eu")), must.Sprint("the hub has no interest of the listed pair"))
	must.False(t, interest(tree.eu, flowControl("ap")), must.Sprint("the hub has interest of a pair us does not list"))

	// ap is in the grant of the hub, sa in none.
	must.NoError(t, tree.us.SetFederationRegions([]string{"eu", "us", "ap", "sa"}))
	must.True(t, interest(tree.us, flowControl("ap")), must.Sprint("the spoke does not import the new pair of ap"))
	must.True(t, interest(tree.us, flowControl("sa")), must.Sprint("the spoke does not import the new pair of sa"))

	// The positive control: the spoke sends the subscription of the new pair
	// the grant has after the reload.
	eventually(t, federationLinkTimeout, func() error {
		if !interest(tree.eu, flowControl("ap")) {
			return errors.New("the hub has no interest of the new pair us to ap")
		}
		return nil
	})

	// A delivery of the listed pair passes the link after the subscriptions
	// of the new list; the clients of us reconnect after the reload.
	TestPublish(t, tree.us, usjs, FederationCapacitySubject("us"), []byte("after"), 1)
	waitLastSeq(t, eujs, spec.Name, 2)
	// The new pair works: a mirror in ap gets both messages.
	federationMirror(t, usjs, apjs, spec, "ap")
	waitLastSeq(t, apjs, spec.Name, 2)

	time.Sleep(2 * time.Second)
	must.False(t, interest(tree.eu, flowControl("sa")), must.Sprint("the spoke sent a subscription outside its grant"))
	must.Eq(t, hubSide, federationLeafID(t, tree.eu, "us1"))
	must.Eq(t, spokeSide, federationLeafID(t, tree.us, "eu1"))
	for region, logs := range tree.logs {
		must.StrNotContains(t, logs.String(), "Violation", must.Sprintf("the log of %s", region))
	}
}

// A spoke whose bus restarts clustered (a second server joined its region)
// starts with its remote and dials the hub again.
func TestFederationLink_ClusteredKeepsRemote(t *testing.T) {
	tree := startFederationTree(t)
	before := federationLeafID(t, tree.eu, "us1")

	// A route to nowhere: the bus restarts clustered and waits for the peer.
	must.NoError(t, tree.us.SetRoutes([]string{"127.0.0.1:1"}))
	must.True(t, tree.us.Clustered())
	waitFederationLeafs(t, tree.us, 1)
	must.Eq(t, "eu", tree.us.FederationLinks()[0].Region)
	eventually(t, federationLinkTimeout, func() error {
		leafz, err := tree.eu.server().Leafz(&natsserver.LeafzOptions{Account: FederationLinkAccountName})
		if err != nil {
			return err
		}
		for _, l := range leafz.Leafs {
			if l.Name == "us1" && l.ID != before {
				return nil
			}
		}
		return fmt.Errorf("the hub has no new link of us1: %d links", len(leafz.Leafs))
	})
}

// The links of the hub are incoming, one per spoke; a spoke has one outgoing
// link to the origin.
func TestFederationLink_Links(t *testing.T) {
	tree := startFederationTree(t)

	hub := tree.eu.FederationLinks()
	must.Len(t, 2, hub)
	must.Eq(t, "ap", hub[0].Region)
	must.Eq(t, "us", hub[1].Region)
	for i, peer := range []string{"ap1", "us1"} {
		must.False(t, hub[i].Outgoing)
		must.Eq(t, peer, hub[i].Server)
		must.StrHasPrefix(t, "127.0.0.1:", hub[i].Address)
		must.NotEq(t, "", hub[i].RTT)
		must.Eq(t, federationLeafID(t, tree.eu, peer), hub[i].ID)
	}

	spoke := tree.us.FederationLinks()
	must.Len(t, 1, spoke)
	must.Eq(t, FederationLink{
		Region:   "eu",
		Server:   "eu1",
		Address:  tree.hubAddr,
		Outgoing: true,
		RTT:      spoke[0].RTT,
		ID:       federationLeafID(t, tree.us, "eu1"),
	}, spoke[0])

	// The remote in use, as a copy.
	remote := tree.us.FederationRemote()
	must.True(t, remote.Equal(tree.remote("us")))
	remote.URLs[0] = "changed:1"
	must.True(t, tree.us.FederationRemote().Equal(tree.remote("us")))
	must.Nil(t, tree.eu.FederationRemote())
}

// An equal remote is no change: the links stay and the clients of the bus
// are not reconnected. A changed one is a reload, which reconnects them.
func TestFederationLink_SetRemoteUnchanged(t *testing.T) {
	tree := startFederationTree(t)
	_, port, err := net.SplitHostPort(tree.hubAddr)
	must.NoError(t, err)
	urls := []string{"us@" + tree.hubAddr, "us@localhost:" + port}

	// A changed remote: the reload reconnects the client.
	changed, err := tree.us.Connect(nats.ReconnectWait(20 * time.Millisecond))
	must.NoError(t, err)
	defer changed.Close()
	must.NoError(t, tree.us.SetFederationRemote(&FederationRemote{Origin: "eu", URLs: urls}))
	eventually(t, federationLinkTimeout, func() error {
		if changed.Stats().Reconnects == 0 || !changed.IsConnected() {
			return fmt.Errorf("%v, %d reconnects", changed.Status(), changed.Stats().Reconnects)
		}
		return nil
	})
	waitFederationLeafs(t, tree.us, 1)
	waitFederationLeafs(t, tree.eu, 2)

	hubSide := federationLeafID(t, tree.eu, "us1")
	kept, err := tree.us.Connect()
	must.NoError(t, err)
	defer kept.Close()
	must.NoError(t, kept.Flush())

	reordered := &FederationRemote{Origin: "eu", URLs: []string{urls[1], urls[0]}}
	must.NoError(t, tree.us.SetFederationRemote(reordered))
	time.Sleep(time.Second)
	must.NoError(t, kept.Flush())
	must.Eq(t, uint64(0), kept.Stats().Reconnects)
	must.Eq(t, hubSide, federationLeafID(t, tree.eu, "us1"))
}

// Status lists the links of FEDLINK apart from the CDC leaves, the
// JetStream domain, and the account of every stream.
func TestFederationLink_Status(t *testing.T) {
	tree := startFederationTree(t)

	hub, err := tree.eu.Status()
	must.NoError(t, err)
	must.Eq(t, "fed-eu", hub.Domain)
	must.Len(t, 2, hub.FederationLinks)
	for i, region := range []string{"ap", "us"} {
		l := hub.FederationLinks[i]
		must.Eq(t, region, l.Region)
		must.Eq(t, region+"1", l.Server)
		must.False(t, l.Outgoing)
		must.NotEq(t, "", l.Address)
	}
	// The federation leaves are no CDC leaves.
	must.Zero(t, hub.Connections.Leaves)

	spoke, err := tree.us.Status()
	must.NoError(t, err)
	must.Eq(t, "fed-us", spoke.Domain)
	must.Len(t, 1, spoke.FederationLinks)
	want := structs.BusFederationLink{
		Region:   "eu",
		Server:   "eu1",
		Address:  tree.hubAddr,
		Outgoing: true,
		RTT:      spoke.FederationLinks[0].RTT,
	}
	must.Eq(t, want, *spoke.FederationLinks[0])
	must.Zero(t, spoke.Connections.Leaves)

	var found bool
	for _, sd := range spoke.JetStream.StreamDetails {
		if sd.Name == FederationCapacityStream("us") {
			found = true
			must.Eq(t, FederationAccountName, sd.Account)
		}
	}
	must.True(t, found, must.Sprint("the capacity stream is listed"))
}

// leafPort is the port of the leaf listener of the hub.
func (f *federationTree) leafPort() int {
	return f.eu.config.LeafNodes.Port
}

// forgeCloseWait bounds the wait of forge for the hub to close a link.
const forgeCloseWait = 3 * time.Second

// forge runs send on a fresh raw leaf of the hub as the region user: a link
// the hub closes for a forbidden subject must not hide the next forgery. It
// returns whether the hub closed the link within forgeCloseWait: it does for
// a subject the grant of the link does not allow, and only then.
func (f *federationTree) forge(t *testing.T, name, user string, send func(l *rawLeaf)) bool {
	t.Helper()
	l := dialRawLeaf(t, f.leafPort(), user)
	send(l)
	l.send("PING\r\n")
	deadline := time.Now().Add(forgeCloseWait)
	for !l.isClosed() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	closed := l.isClosed()
	t.Logf("forgery %-40s link closed by the hub: %v", name, closed)
	_ = l.conn.Close()
	return closed
}

// mustNotServed sends a request on fc and checks that the link does not serve
// it: the answer is a timeout, no responders, or the JetStream error 10039
// (not enabled), whichever the path of the request ends in.
func mustNotServed(t *testing.T, fc *nats.Conn, subject string, data []byte) {
	t.Helper()
	msg, err := fc.Request(subject, data, 2*time.Second)
	if err != nil {
		if !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, nats.ErrNoResponders) {
			t.Fatalf("%s: %v", subject, err)
		}
		return
	}
	var answer struct {
		Error *struct {
			Code    int `json:"err_code"`
			Message string
		} `json:"error"`
	}
	must.NoError(t, json.Unmarshal(msg.Data, &answer), must.Sprintf("%s answered %s", subject, msg.Data))
	if answer.Error == nil || answer.Error.Code != 10039 {
		t.Fatalf("%s was served: %s", subject, msg.Data)
	}
}

// consumerInfo is the durable of the stream, or the error of the lookup.
func consumerInfo(t *testing.T, js jetstream.JetStream, stream, durable string) (*jetstream.ConsumerInfo, error) {
	t.Helper()
	c, err := js.PushConsumer(t.Context(), stream, durable)
	if err != nil {
		return nil, err
	}
	return c.Info(t.Context())
}

// threeMirrored is a federation where eu holds the config bucket with three
// keys, mirrored in us and in ap, and the packages store, and us holds its
// capacity stream, mirrored in eu.
type threeMirrored struct {
	tree             *federationTree
	eujs, usjs, apjs jetstream.JetStream
}

func startThreeMirrored(t *testing.T) *threeMirrored {
	t.Helper()
	tree := startFederationTree(t)
	m := &threeMirrored{tree: tree}
	_, m.eujs = federationJetStream(t, tree.eu)
	_, m.usjs = federationJetStream(t, tree.us)
	_, m.apjs = federationJetStream(t, tree.ap)

	config := federationSpec(t, "eu", FederationConfigStream)
	createStream(t, m.eujs, config.SourceConfig(1))
	createStream(t, m.eujs, federationSpec(t, "eu", FederationPackagesStream).SourceConfig(1))
	for i := range 3 {
		_, err := m.eujs.Publish(t.Context(), "$KV."+FederationConfigBucket+".key"+strconv.Itoa(i), []byte("value"))
		must.NoError(t, err)
	}
	federationMirror(t, m.eujs, m.usjs, config, "us")
	federationMirror(t, m.eujs, m.apjs, config, "ap")
	federationMirror(t, m.usjs, m.eujs, federationSpec(t, "eu", FederationCapacityStream("us")), "eu")
	waitLastSeq(t, m.usjs, FederationConfigStream, 3)
	waitLastSeq(t, m.apjs, FederationConfigStream, 3)
	return m
}

// A region, or a leaf that holds the credentials of one and follows no
// rule of the federation, makes no consumer on a stream and deletes or
// resets none of another pair, whatever subject it sends.
func TestFederationLink_ForeignConsumersRefused(t *testing.T) {
	m := startThreeMirrored(t)
	tree := m.tree
	fc, _ := federationJetStream(t, tree.us)
	eufc, _ := federationJetStream(t, tree.eu)

	euUs := FederationMirrorConsumer("eu", "us")
	usEu := FederationMirrorConsumer("us", "eu")
	capacityUs := FederationCapacityStream("us")
	history := "$KV." + FederationConfigBucket + ".history.9.9"
	create, err := json.Marshal(map[string]any{
		"stream_name": FederationPackagesStream,
		"config": map[string]any{
			"name":            "EVIL",
			"deliver_subject": history,
			"ack_policy":      "none",
		},
	})
	must.NoError(t, err)

	before, err := consumerInfo(t, m.eujs, FederationConfigStream, euUs)
	must.NoError(t, err)
	must.True(t, before.Delivered.Stream >= 3, must.Sprintf("delivered %d", before.Delivered.Stream))
	usBefore, err := streamInfo(t, m.usjs, FederationConfigStream)
	must.NoError(t, err)

	createSubject := "$JS.fed-eu.API.CONSUMER.CREATE." + FederationPackagesStream
	deleteEuUs := "$JS.fed-eu.API.CONSUMER.DELETE." + FederationConfigStream + "." + euUs
	deleteUsEu := "$JS.fed-us.API.CONSUMER.DELETE." + capacityUs + "." + usEu
	resetEuUs := "$JS.fed-eu.API.CONSUMER.RESET." + FederationConfigStream + "." + euUs

	// From a client of a region: us asks eu, eu asks us. The reads the links
	// allow are answered on the same connections first, so a link that is
	// down does not pass for a refusal.
	must.NoError(t, readCapacityInfo(fc, "eu"))
	must.NoError(t, readCapacityInfo(eufc, "us"))
	mustNotServed(t, fc, createSubject, create)
	mustNotServed(t, fc, deleteEuUs, nil)
	mustNotServed(t, eufc, deleteUsEu, nil)

	// From a raw leaf with the credentials of ap, each on a link of its own.
	must.True(t, tree.forge(t, "consumer create eu", "ap", func(l *rawLeaf) {
		l.lmsg(createSubject, "_R_.evil.1", "", string(create))
	}), must.Sprint("the hub kept the link of a forbidden subject"))
	must.True(t, tree.forge(t, "consumer delete eu (us's)", "ap", func(l *rawLeaf) {
		l.lmsg(deleteEuUs, "_R_.evil.2", "", "")
	}), must.Sprint("the hub kept the link of a forbidden subject"))
	must.True(t, tree.forge(t, "consumer reset eu (us's)", "ap", func(l *rawLeaf) {
		l.lmsg(resetEuUs, "_R_.evil.3", "", `{"seq":1}`)
	}), must.Sprint("the hub kept the link of a forbidden subject"))
	must.True(t, tree.forge(t, "consumer delete us (eu's)", "ap", func(l *rawLeaf) {
		l.lmsg(deleteUsEu, "_R_.evil.4", "", "")
	}), must.Sprint("the hub kept the link of a forbidden subject"))
	time.Sleep(time.Second)

	packages, err := streamInfo(t, m.eujs, FederationPackagesStream)
	must.NoError(t, err)
	must.Eq(t, 0, packages.State.Consumers, must.Sprint("a consumer was made on the packages"))
	after, err := consumerInfo(t, m.eujs, FederationConfigStream, euUs)
	must.NoError(t, err, must.Sprint("the durable of eu to us is gone"))
	must.True(t, after.Delivered.Stream >= 3, must.Sprintf("the durable was reset: delivered %d", after.Delivered.Stream))
	_, err = consumerInfo(t, m.eujs, FederationConfigStream, FederationMirrorConsumer("eu", "ap"))
	must.NoError(t, err)
	_, err = consumerInfo(t, m.usjs, capacityUs, usEu)
	must.NoError(t, err, must.Sprint("the durable of us to eu is gone"))
	usAfter, err := streamInfo(t, m.usjs, FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, usBefore.State.Msgs, usAfter.State.Msgs)
	must.Eq(t, usBefore.State.LastSeq, usAfter.State.LastSeq)

	for region, js := range map[string]jetstream.JetStream{"eu": m.eujs, "us": m.usjs, "ap": m.apjs} {
		st, err := js.Stream(t.Context(), FederationConfigStream)
		must.NoError(t, err)
		_, err = st.GetLastMsgForSubject(t.Context(), history)
		must.True(t, errors.Is(err, jetstream.ErrMsgNotFound), must.Sprintf("%s holds %s: %v", region, history, err))
	}
}

// A leaf that holds the credentials of ap and subscribes to everything gets
// no delivery and no flow-control answer of a pair of other regions, and its
// forged deliveries and answers change nothing.
func TestFederationLink_ForeignDeliveriesRefused(t *testing.T) {
	m := startThreeMirrored(t)
	tree := m.tree
	fc, _ := federationJetStream(t, tree.us)
	euUs := FederationMirrorConsumer("eu", "us")

	sniffer := dialRawLeaf(t, tree.leafPort(), "ap")
	sniffer.subscribe(
		FederationDeliverRoot+".>",
		FederationDeliverRoot+".*.us.>",
		"$JS.FC.>",
		"$KV.>",
		"norca.federation.>",
		">",
	)
	time.Sleep(500 * time.Millisecond)
	must.False(t, sniffer.isClosed(), must.Sprint("the hub closed the link of a subscription"))

	// Traffic of other pairs: us reads the capacity of eu, and eu writes the
	// config the mirror in us follows.
	for range 3 {
		must.NoError(t, readCapacityInfo(fc, "eu"))
	}
	for i := range 5 {
		_, err := m.eujs.Publish(t.Context(), "$KV."+FederationConfigBucket+".current", []byte("epoch-"+strconv.Itoa(i)))
		must.NoError(t, err)
	}
	waitLastSeq(t, m.usjs, FederationConfigStream, 8)
	waitLastSeq(t, m.apjs, FederationConfigStream, 8)

	// The floor has caught up with the stream before the forgeries: the
	// flow-control answers of the mirror move it, and nothing else may.
	const floor = 8
	eventually(t, federationLinkTimeout, func() error {
		info, err := consumerInfo(t, m.eujs, FederationConfigStream, euUs)
		if err != nil {
			return err
		}
		if info.AckFloor.Stream != floor {
			return fmt.Errorf("the ack floor is %d, want %d", info.AckFloor.Stream, floor)
		}
		return nil
	})
	current := func() string {
		t.Helper()
		st, err := m.usjs.Stream(t.Context(), FederationConfigStream)
		must.NoError(t, err)
		msg, err := st.GetLastMsgForSubject(t.Context(), "$KV."+FederationConfigBucket+".current")
		must.NoError(t, err)
		return string(msg.Data)
	}
	must.Eq(t, "epoch-4", current())

	// A delivery the durable of us would take: the next sequence, with a
	// valid ack reply.
	delivery := FederationDeliverSubject("eu", "us", FederationConfigStream)
	must.True(t, tree.forge(t, "delivery eu to us", "ap", func(l *rawLeaf) {
		l.lmsg(delivery, "$JS.ACK."+FederationConfigStream+"."+euUs+".1.9.9.1700000000000000000.0", "", "epoch-forged")
	}), must.Sprint("the hub kept the link of a forbidden subject"))
	must.True(t, tree.forge(t, "delivery eu to us, no reply", "ap", func(l *rawLeaf) {
		l.lmsg(delivery, "", "", "epoch-forged")
	}), must.Sprint("the hub kept the link of a forbidden subject"))
	must.True(t, tree.forge(t, "flow control answer of us", "ap", func(l *rawLeaf) {
		l.lmsg("$JS.FC."+FederationConfigStream+"."+euUs+".abcd", "", "", "")
	}), must.Sprint("the hub kept the link of a forbidden subject"))
	time.Sleep(2 * time.Second)

	must.Eq(t, "epoch-4", current())
	info, err := consumerInfo(t, m.eujs, FederationConfigStream, euUs)
	must.NoError(t, err)
	must.Eq(t, uint64(floor), info.AckFloor.Stream)
	usInfo, err := streamInfo(t, m.usjs, FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, uint64(8), usInfo.State.LastSeq)

	// What the hub sent to the sniffer: nothing of another region's pair. The
	// sniffer does receive what its grant allows: the answers of the reads
	// that passed, and the deliveries of the mirror of ap.
	must.False(t, sniffer.isClosed())
	var replies, own int
	for _, subject := range sniffer.subjects() {
		if strings.HasPrefix(subject, federationReplyRoot+".") {
			replies++
		}
		if strings.HasPrefix(subject, FederationDeliverRoot+".eu.ap.") {
			own++
		}
	}
	t.Logf("the sniffer got %d replies and %d deliveries of ap", replies, own)
	must.True(t, replies > 0, must.Sprint("the sniffer got no _R_ message: its interest or the parse is broken"))
	must.True(t, own > 0, must.Sprint("the sniffer got no delivery of its own region"))
	for _, subject := range sniffer.subjects() {
		tokens := strings.Split(subject, ".")
		switch {
		case tokens[0] == FederationDeliverRoot:
			if len(tokens) < 3 || tokens[2] != "ap" {
				t.Errorf("the sniffer got a delivery of another region: %s", subject)
			}
		case strings.HasPrefix(subject, "$JS.FC."):
			if len(tokens) >= 4 {
				if parts := strings.Split(tokens[3], "_"); len(parts) == 3 && parts[2] != "ap" {
					t.Errorf("the sniffer got a flow-control answer of another region: %s", subject)
				}
			}
		case tokens[0] == federationReplyRoot:
		default:
			t.Errorf("the sniffer got %s", subject)
		}
	}
}

// R1: a reply of a service import comes back on a random _R_ subject, and a
// leaf of any region that listens to _R_.> reads what passes the hub. It
// reads information it could request itself. It cannot forge an answer: the
// one that came is the only one the requester takes.
func TestFederationLink_KnownLimitReplyRead(t *testing.T) {
	m := startThreeMirrored(t)
	tree := m.tree
	fc, _ := federationJetStream(t, tree.us)

	sniffer := dialRawLeaf(t, tree.leafPort(), "ap")
	sniffer.subscribe(federationReplyRoot + ".>")
	time.Sleep(500 * time.Millisecond)

	inbox, err := fc.SubscribeSync(InternalInboxPrefix + ".r1")
	must.NoError(t, err)
	must.NoError(t, fc.Flush())
	must.NoError(t, fc.PublishRequest(streamInfoSubject("eu"), InternalInboxPrefix+".r1", nil))
	answer, err := inbox.NextMsg(5 * time.Second)
	must.NoError(t, err)
	var info streamInfoAnswer
	must.NoError(t, json.Unmarshal(answer.Data, &info))
	must.Eq(t, FederationCapacityStream("eu"), info.Config.Name)

	// The pin: the sniffer saw the stream info of eu on an _R_ subject.
	var seen []string
	eventually(t, 5*time.Second, func() error {
		seen = nil
		for _, subject := range sniffer.subjects() {
			if !strings.HasPrefix(subject, federationReplyRoot+".") {
				continue
			}
			for _, data := range sniffer.payloadsOf(subject) {
				if strings.Contains(data, `"name":"`+FederationCapacityStream("eu")+`"`) {
					seen = append(seen, subject)
				}
			}
		}
		if len(seen) == 0 {
			return errors.New("the sniffer did not read the stream info of eu on an _R_ subject")
		}
		return nil
	})
	t.Logf("the sniffer read the answer on %v", seen)

	// Forged answers on the subject it read and on a guessed one reach no
	// inbox: the requester has one message.
	for _, subject := range append(slices.Clone(seen), "_R_.abcdef.ghijkl") {
		// The grant allows _R_.>, so the hub keeps the link: that is the limit.
		must.False(t, tree.forge(t, "answer on "+subject, "ap", func(l *rawLeaf) {
			l.lmsg(subject, "", "", `{"config":{"name":"forged"}}`)
		}))
	}
	time.Sleep(time.Second)
	must.Eq(t, 0, func() int { n, _, _ := inbox.Pending(); return n }(), must.Sprint("a forged answer arrived"))
	delivered, err := inbox.Delivered()
	must.NoError(t, err)
	must.Eq(t, int64(1), delivered)
}

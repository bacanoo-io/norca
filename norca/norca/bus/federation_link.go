// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"cmp"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	// FederationLinkAccountName is the account both ends of a federation
	// leaf link bind: the spoke's remote and the hub's grant. It has no
	// JetStream and holds no stream; it carries only what the account
	// FEDERATION exports to it and imports from it.
	FederationLinkAccountName = "FEDLINK"

	// FederationDeliverRoot is the root of the delivery subjects of the
	// durables of the federation mirrors, see FederationDeliverSubject.
	FederationDeliverRoot = "_NORCA_FEDD"

	// FederationDurableMaxAckPending is the MaxAckPending of every durable of
	// a federation mirror, see FederationDurableConfig.
	FederationDurableMaxAckPending = 1000
)

const (
	// federationDurablePrefix starts the name of the durable of a pair.
	federationDurablePrefix = "FEDM_"

	// federationDurableHeartbeat is the idle heartbeat of the durables, the
	// value a durable of a mirror needs.
	federationDurableHeartbeat = time.Second

	// federationReplyRoot is the root of the reply subjects NATS puts on a
	// request that crosses a service import; the answer comes back on it.
	federationReplyRoot = "_R_"
)

// FederationMirrorConsumer is the name of the durable on a source stream of
// region src that the mirror in region dst follows: one per ordered pair of
// regions, the same on every stream of src.
func FederationMirrorConsumer(src, dst string) string {
	return federationDurablePrefix + structs.BusAssetToken(src) + "_" + structs.BusAssetToken(dst)
}

// FederationDeliverSubject is the subject the durable of the pair (src, dst)
// on the source stream delivers to: one per pair and stream, so the grant of
// a link names the deliveries of its own region only.
func FederationDeliverSubject(src, dst, stream string) string {
	return FederationDeliverRoot + "." + structs.BusAssetToken(src) + "." + structs.BusAssetToken(dst) + "." + stream
}

// FederationDurableConfig is the configuration of the durable push consumer on
// the source stream of region src that the mirror in region dst follows. The
// values are the same for every stream kind:
//
//   - Durable FederationMirrorConsumer(src, dst), delivering to
//     FederationDeliverSubject(src, dst, stream): one name and one delivery
//     subject per pair, which the link grants list literally.
//   - DeliverAll: the mirror sets the position itself, by a reset to its own
//     last sequence + 1, and DeliverAll lets a reset go to any sequence. A
//     durable never starts at the new or the last message.
//   - AckFlowControl, with flow control and an idle heartbeat of one second:
//     a mirror that follows a durable needs this policy, and the policy
//     needs both.
//   - AckWait 0, the only value the server takes with AckFlowControl. The
//     policy has no ack timer: the ack floor moves only when a flow-control
//     answer carries the mirror's last consumer and stream sequence. The
//     consumer asks for an answer when half its byte window is used, when
//     MaxAckPending deliveries are pending, and on an idle heartbeat while
//     messages are pending. A message goes out again only after a reset,
//     never after a timeout.
//   - MaxDeliver -1: with a limit, a delivery the mirror can't store would be
//     given up, and the mirror would fill the gap with skip markers.
//   - MaxAckPending FederationDurableMaxAckPending, set explicitly: it bounds
//     the deliveries between two flow-control answers. Object chunks fill the
//     byte window long before it, the other streams hold few small messages,
//     and a lower count only adds round trips through the hub.
//   - Replicas 0: those of the stream.
//   - No filter, start sequence, inactive threshold or back-off.
func FederationDurableConfig(src, dst, stream string) jetstream.ConsumerConfig {
	name := FederationMirrorConsumer(src, dst)
	return jetstream.ConsumerConfig{
		Name:           name,
		Durable:        name,
		DeliverSubject: FederationDeliverSubject(src, dst, stream),
		DeliverPolicy:  jetstream.DeliverAllPolicy,
		AckPolicy:      jetstream.AckFlowControlPolicy,
		FlowControl:    true,
		IdleHeartbeat:  federationDurableHeartbeat,
		MaxDeliver:     -1,
		MaxAckPending:  FederationDurableMaxAckPending,
	}
}

// FederationDurableDiffers reports whether the configuration have of an
// existing durable differs from want, the one of FederationDurableConfig, in
// a field the source owns. The source owns the fields it sets: the delivery
// subject and policy, the start sequence, the ack policy, the flow control
// and the heartbeat, the ack wait, MaxDeliver, MaxAckPending, the filters and
// the back-off. It also owns two fields it leaves unset: the inactive
// threshold, with which the server would delete the durable while the
// destination region is away, and HeadersOnly, with which the mirror would
// store messages without their bodies. Replicas are owned only when want
// sets them; 0 takes those of the stream. The other fields are the server's
// defaults and are not compared.
func FederationDurableDiffers(have, want jetstream.ConsumerConfig) bool {
	return len(FederationDurableDiff(have, want)) > 0
}

// FederationDurableDiff names the owned fields in which have differs from
// want (see FederationDurableDiffers), by their keys in the server's consumer
// configuration and in a fixed order; nil when none does.
func FederationDurableDiff(have, want jetstream.ConsumerConfig) []string {
	var diff []string
	for _, f := range []struct {
		key    string
		differ bool
	}{
		{"deliver_subject", have.DeliverSubject != want.DeliverSubject},
		{"deliver_policy", have.DeliverPolicy != want.DeliverPolicy},
		{"opt_start_seq", have.OptStartSeq != want.OptStartSeq},
		{"ack_policy", have.AckPolicy != want.AckPolicy},
		{"flow_control", have.FlowControl != want.FlowControl},
		{"idle_heartbeat", have.IdleHeartbeat != want.IdleHeartbeat},
		{"ack_wait", have.AckWait != want.AckWait},
		{"max_deliver", have.MaxDeliver != want.MaxDeliver},
		{"max_ack_pending", have.MaxAckPending != want.MaxAckPending},
		{"filter_subject", have.FilterSubject != want.FilterSubject},
		{"filter_subjects", !slices.Equal(have.FilterSubjects, want.FilterSubjects)},
		{"backoff", !slices.Equal(have.BackOff, want.BackOff)},
		{"inactive_threshold", have.InactiveThreshold != want.InactiveThreshold},
		{"headers_only", have.HeadersOnly != want.HeadersOnly},
		{"num_replicas", want.Replicas != 0 && have.Replicas != want.Replicas},
	} {
		if f.differ {
			diff = append(diff, f.key)
		}
	}
	return diff
}

// FederationPair is what a link carries for one durable: the mirror in
// region Dst of the source stream Stream of region Src. The subjects without
// Local are those a request has on the link and in the account FEDERATION
// of Dst; the Local ones are the same requests in the account FEDERATION of
// Src, after the domain mapping.
type FederationPair struct {
	Src, Dst, Stream string

	// Reset and LocalReset reset the pair's durable: the mirror sets its
	// position with them.
	Reset, LocalReset string

	// FC is the flow-control answers of the mirror to the durable, with a
	// wildcard last token. It is the same subject on both sides.
	FC string

	// Deliver is the delivery subject of the durable.
	Deliver string

	// Info and LocalInfo read the source stream: its generation and epoch,
	// and the subjects it holds.
	Info, LocalInfo string
}

// newFederationPair is the pair of the durable on stream of src for dst.
func newFederationPair(src, dst, stream string) FederationPair {
	durable := FederationMirrorConsumer(src, dst)
	remote := "$JS." + FederationDomain(src) + ".API."
	const local = "$JS.API."
	return FederationPair{
		Src:        src,
		Dst:        dst,
		Stream:     stream,
		Reset:      remote + "CONSUMER.RESET." + stream + "." + durable,
		LocalReset: local + "CONSUMER.RESET." + stream + "." + durable,
		FC:         "$JS.FC." + stream + "." + durable + ".*",
		Deliver:    FederationDeliverSubject(src, dst, stream),
		Info:       remote + "STREAM.INFO." + stream,
		LocalInfo:  local + "STREAM.INFO." + stream,
	}
}

// FederationLinkPlan lists every subject the federation links carry, per
// ordered pair of regions and per stream the source may hold. The grants of
// the hub and the exports and imports of the accounts FEDERATION and FEDLINK
// are all made from this one list, so a subject one of them needs is never
// missing from another.
//
// The pair rule: every ordered pair (source, destination) of two listed
// regions, times the four streams the source may hold: the packages and the
// config, which any region holds once it is the origin, and its own capacity
// and registry. The plan depends on the region list only, never on the
// origin, so an origin move changes no grant and no account.
//
// The literal-entry rule: the resets, the stream reads and the flow-control
// answers are listed one by one, never under a wildcard. The hub passes the
// wildcard interest of one leaf to another only when an entry of the other's
// grant covers it, which an entry with a wildcard before a literal token
// does not; and one subject a spoke uses that its grant lacks makes the hub
// close the whole link. Only the delivery subjects and the replies are
// covered by one wildcard entry per region.
//
// Known limits that stay:
//
//   - R1: the answers of the service imports come back on _R_ subjects, and
//     every grant allows _R_.> both ways, since the reply prefix of a spoke
//     is random. Any spoke can therefore read the answers that pass the hub:
//     stream and consumer information it could request itself. It cannot
//     forge one: the random reply token is visible only after the real
//     answer has passed, and the reply works once.
//   - R3: the hub region is a trusted transit. The traffic between two spokes
//     passes its FEDLINK, where it could be read or forged; a tree of links
//     makes this unavoidable.
type FederationLinkPlan struct {
	pairs []FederationPair
}

// NewFederationLinkPlan is the plan of the regions, which it sorts and
// deduplicates.
func NewFederationLinkPlan(regions []string) *FederationLinkPlan {
	sorted := slices.Clone(regions)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	p := &FederationLinkPlan{}
	for _, src := range sorted {
		streams := []string{
			FederationPackagesStream,
			FederationConfigStream,
			FederationCapacityStream(src),
			FederationRegistryStream(src),
		}
		for _, dst := range sorted {
			if dst == src {
				continue
			}
			for _, stream := range streams {
				p.pairs = append(p.pairs, newFederationPair(src, dst, stream))
			}
		}
	}
	slices.SortFunc(p.pairs, func(a, b FederationPair) int {
		return cmp.Or(cmp.Compare(a.Src, b.Src), cmp.Compare(a.Dst, b.Dst), cmp.Compare(a.Stream, b.Stream))
	})
	return p
}

// Pairs returns every pair of the plan, sorted by source, destination and
// stream.
func (p *FederationLinkPlan) Pairs() []FederationPair {
	return slices.Clone(p.pairs)
}

// Grant is the grant of the hub for the leaf link of region peer, bound to
// the account FEDLINK:
//
//   - Publish, what peer sends into the hub: the reset, the stream read and
//     the flow-control answers of every pair peer mirrors, its own
//     deliveries, and the replies.
//   - Subscribe, what the hub sends to peer: the flow-control answers of
//     every pair peer is the source of, the requests into its own domain,
//     the deliveries to it, and the replies.
//   - The denies of FederationLinkDeny both ways.
//
// The lists are sorted, so the same set of regions gives an Equal grant.
func (p *FederationLinkPlan) Grant(peer string) *Grant {
	var pub, sub []string
	for _, pair := range p.pairs {
		if pair.Dst == peer {
			pub = append(pub, pair.Reset, pair.Info, pair.FC)
		}
		if pair.Src == peer {
			sub = append(sub, pair.FC)
		}
	}
	token := structs.BusAssetToken(peer)
	pub = append(pub,
		FederationDeliverRoot+"."+token+".>",
		federationReplyRoot+".>",
	)
	sub = append(sub,
		"$JS."+FederationDomain(peer)+".API.>",
		FederationDeliverRoot+".*."+token+".>",
		federationReplyRoot+".>",
	)
	return &Grant{
		Kind:          KindFederation,
		Name:          peer,
		Account:       FederationLinkAccountName,
		Publish:       sortedSubjects(pub),
		Subscribe:     sortedSubjects(sub),
		PublishDeny:   FederationLinkDeny(),
		SubscribeDeny: FederationLinkDeny(),
	}
}

// FederationLinkAccounts are the exports and imports of the account
// FEDERATION of a region, each list sorted and deduplicated. FEDLINK imports
// what FEDERATION exports and exports what it imports, under the same
// subjects.
type FederationLinkAccounts struct {
	// ServiceExports and StreamExports serve the durables of the region's own
	// sources: the resets, flow-control answers and stream reads that come
	// in, and the deliveries that go out.
	ServiceExports, StreamExports []string

	// ServiceImports and StreamImports serve the region's mirrors: the
	// resets, flow-control answers and stream reads that go out, and the
	// deliveries that come in.
	ServiceImports, StreamImports []string
}

// Accounts are the exports and imports of the account FEDERATION of region
// own: the local subjects of the pairs own is the source of, and the link
// subjects of the pairs it mirrors.
func (p *FederationLinkPlan) Accounts(own string) FederationLinkAccounts {
	var a FederationLinkAccounts
	for _, pair := range p.pairs {
		if pair.Src == own {
			a.ServiceExports = append(a.ServiceExports, pair.LocalReset, pair.FC, pair.LocalInfo)
			a.StreamExports = append(a.StreamExports, pair.Deliver)
		}
		if pair.Dst == own {
			a.ServiceImports = append(a.ServiceImports, pair.Reset, pair.FC, pair.Info)
			a.StreamImports = append(a.StreamImports, pair.Deliver)
		}
	}
	a.ServiceExports = sortedSubjects(a.ServiceExports)
	a.StreamExports = sortedSubjects(a.StreamExports)
	a.ServiceImports = sortedSubjects(a.ServiceImports)
	a.StreamImports = sortedSubjects(a.StreamImports)
	return a
}

// FederationLinkMappings are the subject mappings configured on the account
// FEDLINK of region own: the requests into the own domain become the local
// JetStream API, which the imports of FEDLINK are keyed on. A leaf link adds
// these mappings to FEDLINK when it connects, but an options reload replaces
// the mappings of every account with the configured ones and adds the domain
// mappings back only for accounts with JetStream, which FEDLINK has not.
func FederationLinkMappings(own string) map[string]string {
	api := "$JS." + FederationDomain(own) + ".API."
	return map[string]string{
		api + "CONSUMER.>": "$JS.API.CONSUMER.>",
		api + "STREAM.>":   "$JS.API.STREAM.>",
	}
}

// sortedSubjects sorts the subjects and drops the repeats; it never returns
// nil.
func sortedSubjects(subjects []string) []string {
	out := slices.Clone(subjects)
	if out == nil {
		out = []string{}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"cmp"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	// FederationAccountName is the account of the bus that links the
	// regions of a federation.
	FederationAccountName = "FEDERATION"

	// FederationPackagesBucket is the object store of the package versions,
	// FederationConfigBucket the key value bucket of the pointers.
	FederationPackagesBucket = "fed-packages"
	FederationConfigBucket   = "fed-config"

	// FederationPackagesStream and FederationConfigStream are the streams
	// behind the two buckets.
	FederationPackagesStream = "OBJ_fed-packages"
	FederationConfigStream   = "KV_fed-config"

	// DefaultFederationMaxBytes is the storage limit of the account
	// FEDERATION; no stream of it has a limit of its own.
	DefaultFederationMaxBytes = 1 << 30
)

// Keys of the metadata of the FEDERATION streams.
const (
	MetaFederationEpoch             = "norca.federation.epoch"
	MetaFederationPromotionNotified = "norca.federation.promotion_notified"
	MetaFederationGeneration        = "norca.federation.generation"
	MetaFederationSourceGeneration  = "norca.federation.source_generation"
	// MetaFederationVersion is the version of the valid pointer of a
	// region's KV_fed-config, carried by its capacity source next to the
	// epoch (MetaFederationEpoch) while that stream is a source and the
	// region's OBJ_fed-packages, a source too, holds the object the pointer
	// names; absent when it does not hold that object. Without a valid
	// pointer it is the highest version with a history entry whose object
	// the region holds, absent when there is none.
	MetaFederationVersion = "norca.federation.version"
	// MetaFederationVersionEpoch is the epoch the version of
	// MetaFederationVersion was published in, carried beside it and absent
	// with it: the epoch in the name of the object that version names. It
	// is not the epoch of the pointer, which a promotion or a raise writes
	// anew on a version published before. A region compares it with the
	// epoch its own version was published in before it discards its copy
	// for the version: the number of an earlier epoch says nothing of the
	// versions of a later one.
	MetaFederationVersionEpoch = "norca.federation.version_epoch"
	// MetaFederationHealed is the time (RFC 3339) at which a mirror was last
	// rebuilt for a lost message, recorded on the rebuilt mirror, so that
	// every leader of the region keeps the interval between two rebuilds.
	MetaFederationHealed = "norca.federation.healed"
	// MetaFederationLineage is the lineage of a region's copy of fed-config
	// (its key lineage, structs.FederationLineageKey), carried by the
	// region's capacity source next to the epoch, whether the copy is a
	// source or a mirror; absent when the copy holds none. The origin's
	// KV_fed-config records under the same metadata key the lineage it was
	// given when it was made, or later when it held none, so that a key
	// write that failed is done again with the same lineage.
	MetaFederationLineage = "norca.federation.lineage"
	// MetaFederationCopyEpoch and MetaFederationCopyVersion are the epoch
	// and the version of the pair of a region's copy of fed-config (its
	// pointer, or without one its highest history entry), carried by the
	// region's capacity source while that copy is a mirror that does not
	// follow the origin the region names: the copy another origin left,
	// which the region keeps until the new origin holds it. They are not
	// the keys of a source (MetaFederationEpoch, MetaFederationVersion): a
	// region never discards its own copy for them. The origin raises its
	// epoch above a copy epoch of its lineage, so that the region can
	// follow it.
	MetaFederationCopyEpoch   = "norca.federation.copy_epoch"
	MetaFederationCopyVersion = "norca.federation.copy_version"
	// MetaFederationCopyOf is the JetStream domain (FederationDomain) of
	// the region that copy follows, carried beside the two keys above;
	// absent when the copy follows no region. A copy that follows a region
	// holds that region's own config, at that region's own epoch, so the
	// region itself never raises its epoch above it, and a copy that does
	// not say whose it is raises none.
	MetaFederationCopyOf = "norca.federation.copy_of"
)

const federationKeyValueDuplicates = 2 * time.Minute

// FederationDomain is the JetStream domain of the servers of a region. It
// is not the domain "norca-<region>" the readers of the change feed emulate.
func FederationDomain(region string) string {
	return "fed-" + structs.BusAssetToken(region)
}

// FederationCapacityStreamPrefix and FederationRegistryStreamPrefix start the
// names of the capacity and registry streams of the regions.
const (
	FederationCapacityStreamPrefix = "FED_CAPACITY_"
	FederationRegistryStreamPrefix = "FED_REGISTRY_"
)

// FederationCapacityStream is the stream of the capacity report of a region.
func FederationCapacityStream(region string) string {
	return FederationCapacityStreamPrefix + structs.BusAssetToken(region)
}

// FederationRegistryStream is the stream of the registry report of a region.
func FederationRegistryStream(region string) string {
	return FederationRegistryStreamPrefix + structs.BusAssetToken(region)
}

// FederationCapacitySubject is the one subject of the capacity stream of a
// region.
func FederationCapacitySubject(region string) string {
	return "norca.federation.capacity." + SubjectToken(region)
}

// FederationRegistrySubject is the one subject of the registry stream of a
// region.
func FederationRegistrySubject(region string) string {
	return "norca.federation.registry." + SubjectToken(region)
}

// FederationStreamSpec describes one FEDERATION stream: where its messages
// are written (the source in SourceRegion) and what a mirror of it follows.
type FederationStreamSpec struct {
	Name     string
	Subjects []string

	// SourceRegion is the region whose servers hold the source stream: the
	// origin for the packages and the config, the region itself for its
	// capacity and registry.
	SourceRegion string
}

// FederationStreamSpecs lists the streams of the account FEDERATION in a
// federation with the given origin: the object store and the bucket, then
// the capacity and the registry stream of every region, regions sorted.
func FederationStreamSpecs(origin string, regions []string) []FederationStreamSpec {
	sorted := slices.Clone(regions)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	specs := []FederationStreamSpec{
		{
			Name: FederationPackagesStream,
			Subjects: []string{
				"$O." + FederationPackagesBucket + ".C.>",
				"$O." + FederationPackagesBucket + ".M.>",
			},
			SourceRegion: origin,
		},
		{
			Name:         FederationConfigStream,
			Subjects:     []string{"$KV." + FederationConfigBucket + ".>"},
			SourceRegion: origin,
		},
	}
	for _, r := range sorted {
		specs = append(specs,
			FederationStreamSpec{
				Name:         FederationCapacityStream(r),
				Subjects:     []string{FederationCapacitySubject(r)},
				SourceRegion: r,
			},
			FederationStreamSpec{
				Name:         FederationRegistryStream(r),
				Subjects:     []string{FederationRegistrySubject(r)},
				SourceRegion: r,
			},
		)
	}
	return specs
}

// SourceConfig is the configuration of the stream where it is written. The
// packages and the config have the shape nats.go gives an object store and a
// key value bucket, so the clients of the buckets work on them. The streams
// have no MaxBytes: the limit of the account bounds them all.
func (f FederationStreamSpec) SourceConfig(replicas int) jetstream.StreamConfig {
	cfg := jetstream.StreamConfig{
		Name:     f.Name,
		Subjects: slices.Clone(f.Subjects),
		Storage:  jetstream.FileStorage,
		Replicas: replicas,
		MaxBytes: -1,
	}
	switch f.Name {
	case FederationPackagesStream:
		cfg.Discard = jetstream.DiscardNew
		cfg.AllowRollup = true
		cfg.AllowDirect = true
	case FederationConfigStream:
		cfg.MaxMsgsPerSubject = 1
		cfg.AllowRollup = true
		cfg.DenyDelete = true
		cfg.AllowDirect = true
		cfg.Discard = jetstream.DiscardNew
		cfg.Duplicates = federationKeyValueDuplicates
	default:
		cfg.MaxMsgsPerSubject = 1
	}
	return cfg
}

// MirrorConfig is the configuration of the stream in region own that follows
// the source in SourceRegion. It is the source configuration without
// subjects: a promotion only adds the subjects, and JetStream does not let
// DenyDelete be turned off later.
//
// The mirror follows the durable of its pair on the source,
// FederationMirrorConsumer(SourceRegion, own), which delivers to
// FederationDeliverSubject(SourceRegion, own, Name): the source makes and
// owns the durable, and the mirror only resets it, so no consumer is ever
// made over a link. It has no start sequence and no filter: the durable's
// position decides where it starts.
func (f FederationStreamSpec) MirrorConfig(own string, replicas int) jetstream.StreamConfig {
	cfg := f.SourceConfig(replicas)
	cfg.Subjects = nil
	cfg.Mirror = &jetstream.StreamSource{
		Name:   f.Name,
		Domain: FederationDomain(f.SourceRegion),
		Consumer: &jetstream.StreamConsumerSource{
			Name:           FederationMirrorConsumer(f.SourceRegion, own),
			DeliverSubject: FederationDeliverSubject(f.SourceRegion, own, f.Name),
		},
	}
	return cfg
}

// FederationLinkDeny lists the subjects a federation link never carries,
// whatever its allow lists say: those of the object stores ($O.>) and of the
// buckets ($KV.>), and those of the capacity and registry streams. A mirror
// gets their messages as deliveries of its durable, on the delivery subject
// of its pair. The spokes hold the list as the static denies of their
// remote.
func FederationLinkDeny() []string {
	return []string{"$O.>", "$KV.>", "norca.federation.>"}
}

// FederationRemote is the leaf node remote of a server of a spoke region to
// the servers of the origin, in the account FEDLINK.
type FederationRemote struct {
	// Origin is the region of the hub.
	Origin string

	// URLs are the leaf listeners of the origin's servers, "host:port". The
	// URLs a Norca server computes carry no user: the federation link
	// authenticates by certificate. "user@host:port" is a test path of this
	// package only: the user arrives as Credentials.Token of the leaf, which
	// the test authorizers read. The logs and errors of the bus show the URLs
	// as host:port (urlsWithoutUser).
	URLs []string

	// TLS is the configuration of the dial, nil without TLS. TLSGeneration
	// changes with it: a new *tls.Config of the same generation is no change.
	TLS           *tls.Config
	TLSGeneration uint64
}

// Equal reports whether two remotes are the same by value: the origin, the
// URLs in any order and the TLS generation. The TLS pointer is not compared.
func (r *FederationRemote) Equal(o *FederationRemote) bool {
	if r == nil || o == nil {
		return r == o
	}
	return r.Origin == o.Origin && r.TLSGeneration == o.TLSGeneration && r.SameURLs(o)
}

// SameURLs reports whether two remotes dial the same URLs, in any order and
// each counted once, whatever their origin and TLS.
func (r *FederationRemote) SameURLs(o *FederationRemote) bool {
	if r == nil || o == nil {
		return r == o
	}
	return slices.Equal(sortedURLs(r.URLs), sortedURLs(o.URLs))
}

// sortedURLs returns a sorted copy of the URLs, each once.
func sortedURLs(urls []string) []string {
	sorted := slices.Clone(urls)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

// urlsWithoutUser returns the URLs of a remote for the logs: sorted, each as
// host:port without its user.
func urlsWithoutUser(urls []string) []string {
	out := make([]string, 0, len(urls))
	for _, u := range urls {
		out = append(out, withoutUser(u))
	}
	return sortedURLs(out)
}

// withoutUser drops the "user@" of a remote URL.
func withoutUser(u string) string {
	if i := strings.LastIndex(u, "@"); i >= 0 {
		return u[i+1:]
	}
	return u
}

// clone returns a copy whose URLs the caller can't change; the TLS
// configuration is shared.
func (r *FederationRemote) clone() *FederationRemote {
	if r == nil {
		return nil
	}
	c := *r
	c.URLs = sortedURLs(r.URLs)
	return &c
}

// leafRemote is the NATS remote of the federation remote: bound to the
// account FEDLINK on both ends, with the static deny lists of the spoke
// (FederationLinkDeny); the allow lists come from the hub's grant.
func (r *FederationRemote) leafRemote() (*natsserver.RemoteLeafOpts, error) {
	urls := sortedURLs(r.URLs)
	if len(urls) == 0 {
		return nil, errors.New("bus: the federation remote has no URL")
	}
	parsed := make([]*url.URL, 0, len(urls))
	for _, u := range urls {
		p, err := url.Parse("nats-leaf://" + u)
		if err != nil {
			// The error of net/url quotes the whole URL, user included.
			var uerr *url.Error
			if errors.As(err, &uerr) {
				err = uerr.Err
			}
			return nil, fmt.Errorf("bus: federation remote URL %q: %w", withoutUser(u), err)
		}
		if p.Hostname() == "" || p.Port() == "" {
			return nil, fmt.Errorf("bus: federation remote URL %q: want [user@]host:port", withoutUser(u))
		}
		parsed = append(parsed, p)
	}
	return &natsserver.RemoteLeafOpts{
		LocalAccount: FederationLinkAccountName,
		URLs:         parsed,
		TLS:          r.TLS != nil,
		TLSConfig:    r.TLS,
		TLSTimeout:   5,
		DenyImports:  FederationLinkDeny(),
		DenyExports:  FederationLinkDeny(),
	}, nil
}

// SetFederationRemote sets the leaf node remote of the account FEDLINK;
// nil removes it. A remote Equal to the current one changes nothing. Any
// other is an options reload of the embedded server, which reconnects the
// server's clients once; a change of the URLs replaces the remote, so its
// link is closed and dialed again. A bus that becomes clustered keeps it.
//
// A new TLS configuration (a new TLSGeneration) is used by the next dial
// only: NATS keeps an existing link and does not check it again from this
// side. A caller that must have the link checked under the new configuration
// removes the remote first (nil), which closes the link, then sets the new
// one; the Norca server does so when the new configuration refuses the hub of
// the open link.
func (s *Server) SetFederationRemote(r *FederationRemote) error {
	var remotes []*natsserver.RemoteLeafOpts
	if r != nil {
		remote, err := r.leafRemote()
		if err != nil {
			return err
		}
		remotes = []*natsserver.RemoteLeafOpts{remote}
	}

	s.routesLock.Lock()
	defer s.routesLock.Unlock()
	if s.fedRemote.Equal(r) {
		return nil
	}
	opts := s.opts.Clone()
	opts.LeafNode.Remotes = remotes
	if err := s.reload(s.ns, opts); err != nil {
		return fmt.Errorf("bus: reloading the federation remote: %w", err)
	}
	s.nsLock.Lock()
	s.opts, s.fedRemote = opts, r.clone()
	s.nsLock.Unlock()
	if r == nil {
		s.logger.Info("federation remote removed")
	} else {
		s.logger.Info("federation remote set", "origin", r.Origin, "urls", urlsWithoutUser(r.URLs),
			"tls_generation", r.TLSGeneration)
	}
	return nil
}

// FederationRemote returns the federation remote in use, nil without one. The
// copy's URLs are the caller's; its TLS configuration is shared and must not
// be changed.
func (s *Server) FederationRemote() *FederationRemote {
	s.nsLock.RLock()
	defer s.nsLock.RUnlock()
	return s.fedRemote.clone()
}

// SetFederationRegions applies a new region list of the federation to the
// accounts FEDERATION and FEDLINK: their exports and imports, made from the
// plan of the list (FederationLinkPlan). The regions are sorted and
// deduplicated; the same set changes nothing and returns nil.
//
// A new set is an options reload of the embedded server with the accounts of
// the new list. NATS updates the configured accounts in place and keeps the
// leaf links, and the clients of the server reconnect, as on every reload of
// the bus. The new list is kept for every later reload and for a restart of
// the bus clustered. Whether a link's grant still fits the new list is for
// the caller to check (Revalidate).
//
// The same set is found under nsLock alone, before routesLock is taken: a
// reload of the agent's configuration that keeps the list returns at once,
// and does not wait behind a route change that is still running, such as a
// restart of the bus clustered. A new set waits for it, and is compared
// again under routesLock.
//
// Calls must not overlap: one that finds the set it asks for while another
// call is still applying a different set returns at once, and the other
// set is applied after it. The Norca server calls it from its configuration
// reload (Server.Reload, through reloadFederation) and from its federation
// remote loop, which gives the list again after a reload whose call failed;
// both go through one mutex of the server (syncFederationBusRegions), one
// call after the other.
func (s *Server) SetFederationRegions(regions []string) error {
	sorted := slices.Clone(regions)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	if slices.Equal(s.FederationRegions(), sorted) {
		return nil
	}

	s.routesLock.Lock()
	defer s.routesLock.Unlock()
	current := slices.Clone(s.config.FederationRegions)
	slices.Sort(current)
	if slices.Equal(slices.Compact(current), sorted) {
		return nil
	}
	cfg := s.config.Copy()
	cfg.FederationRegions = sorted
	accounts, err := newAccounts(cfg)
	if err != nil {
		return err
	}
	opts := s.opts.Clone()
	opts.Accounts = accounts
	if err := s.reload(s.ns, opts); err != nil {
		return fmt.Errorf("bus: reloading the accounts of the federation regions: %w", err)
	}
	s.nsLock.Lock()
	s.opts = opts
	s.config.FederationRegions = sorted
	s.nsLock.Unlock()
	s.logger.Info("federation regions set; the clients of the bus reconnect", "regions", sorted)
	return nil
}

// FederationRegions returns the region list the accounts FEDERATION and
// FEDLINK are made from, sorted and deduplicated: that of the configuration,
// or of the last SetFederationRegions that applied.
func (s *Server) FederationRegions() []string {
	s.nsLock.RLock()
	regions := slices.Clone(s.config.FederationRegions)
	s.nsLock.RUnlock()
	slices.Sort(regions)
	return slices.Compact(regions)
}

// federationRemotes are the leaf remotes of the current federation remote,
// for a server being started; the caller holds routesLock.
func (s *Server) federationRemotes() ([]*natsserver.RemoteLeafOpts, error) {
	if s.fedRemote == nil {
		return nil, nil
	}
	remote, err := s.fedRemote.leafRemote()
	if err != nil {
		return nil, err
	}
	return []*natsserver.RemoteLeafOpts{remote}, nil
}

// FederationLink is a leaf node link of the account FEDLINK.
type FederationLink struct {
	// Region is the region at the other end: the origin for the outgoing
	// link of a spoke, the region of the grant for an incoming one (empty
	// while the connection is not known to the authentication).
	Region string

	// Server is the name of the server at the other end, Address its
	// host:port.
	Server  string
	Address string

	// Outgoing is set when this server dialed the link (a spoke's remote).
	Outgoing bool

	// RTT is the round-trip time NATS measured.
	RTT string

	// ID is the NATS connection ID of the link on this server: a link that
	// was closed and dialed again has a new one.
	ID uint64
}

// FederationLinks lists the leaf node links of the account FEDLINK of this
// server, by region and server.
func (s *Server) FederationLinks() []FederationLink {
	leafz, err := s.server().Leafz(&natsserver.LeafzOptions{Account: FederationLinkAccountName})
	if err != nil {
		// Leafz does not fail in nats-server 2.15.
		s.logger.Debug("listing the federation links failed", "error", err)
		return []FederationLink{}
	}

	var origin string
	s.nsLock.RLock()
	if s.fedRemote != nil {
		origin = s.fedRemote.Origin
	}
	s.nsLock.RUnlock()

	links := make([]FederationLink, 0, len(leafz.Leafs))
	s.l.Lock()
	for _, l := range leafz.Leafs {
		link := FederationLink{
			Server:   l.Name,
			Address:  net.JoinHostPort(l.IP, strconv.Itoa(l.Port)),
			Outgoing: l.IsSpoke,
			RTT:      l.RTT,
			ID:       l.ID,
		}
		if l.IsSpoke {
			link.Region = origin
		} else if c, ok := s.clients[l.ID]; ok && c.grant.Kind == KindFederation {
			link.Region = c.grant.Name
		}
		links = append(links, link)
	}
	s.l.Unlock()

	slices.SortFunc(links, func(a, b FederationLink) int {
		return cmp.Or(cmp.Compare(a.Region, b.Region), cmp.Compare(a.Server, b.Server),
			cmp.Compare(a.Address, b.Address))
	})
	return links
}

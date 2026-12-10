// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"net"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

// Status returns the status of the embedded server: routes, JetStream and
// connections.
func (s *Server) Status() (*structs.BusStatus, error) {
	ns := s.server()
	varz, err := ns.Varz(nil)
	if err != nil {
		return nil, err
	}
	st := &structs.BusStatus{
		Enabled:      true,
		Server:       s.config.ServerName,
		Cluster:      s.config.Region,
		ClientURL:    ns.ClientURL(),
		Clustered:    s.Clustered(),
		ClusterPort:  s.config.ClusterPort,
		LeafNodePort: leafPort(s.config),
		TLS:          s.tlsEnabled(),
		Started:      varz.Start,
		Connections: &structs.BusConnections{
			InMsgs:   varz.InMsgs,
			OutMsgs:  varz.OutMsgs,
			InBytes:  varz.InBytes,
			OutBytes: varz.OutBytes,
		},
	}

	st.FederationLinks = []*structs.BusFederationLink{}
	for _, l := range s.FederationLinks() {
		st.FederationLinks = append(st.FederationLinks, &structs.BusFederationLink{
			Region:   l.Region,
			Server:   l.Server,
			Address:  l.Address,
			Outgoing: l.Outgoing,
			RTT:      l.RTT,
		})
	}

	routez, err := ns.Routez(nil)
	if err != nil {
		return nil, err
	}
	for _, r := range routez.Routes {
		st.Routes = append(st.Routes, &structs.BusRoute{
			Server:   r.RemoteName,
			Address:  net.JoinHostPort(r.IP, strconv.Itoa(r.Port)),
			Outgoing: r.DidSolicit,
			RTT:      r.RTT,
		})
	}

	jsz, err := ns.Jsz(&natsserver.JSzOptions{Accounts: true, Streams: true, Config: true})
	if err != nil {
		return nil, err
	}
	if !jsz.Disabled {
		js := &structs.BusJetStream{
			Memory:     jsz.Memory,
			Storage:    jsz.Store,
			MaxMemory:  jsz.Config.MaxMemory,
			MaxStorage: jsz.Config.MaxStore,
			Streams:    jsz.Streams,
			Consumers:  jsz.Consumers,
			Messages:   jsz.Messages,
			Bytes:      jsz.Bytes,
		}
		st.Domain = jsz.Config.Domain
		if jsz.Meta != nil {
			js.MetaLeader = jsz.Meta.Leader
			js.ClusterSize = jsz.Meta.Size
		} else {
			js.MetaLeader = s.config.ServerName
			js.ClusterSize = 1
		}
		for _, acc := range jsz.AccountDetails {
			for _, sd := range acc.Streams {
				stream := busStream(&sd, s.config.ServerName)
				stream.Account = acc.Name
				js.StreamDetails = append(js.StreamDetails, stream)
			}
		}
		st.JetStream = js
	}

	connz, err := ns.Connz(&natsserver.ConnzOptions{Username: true, Limit: s.config.MaxConnections + 100})
	if err != nil {
		return nil, err
	}
	conns := st.Connections
	// The leaves of CDC readers; the links of FEDLINK are listed apart.
	if leafz, err := ns.Leafz(nil); err == nil {
		for _, l := range leafz.Leafs {
			if l.Account != FederationLinkAccountName {
				conns.Leaves++
			}
		}
	}
	for _, c := range connz.Conns {
		conns.Total++
		kind, _, _ := strings.Cut(c.AuthorizedUser, ":")
		switch kind {
		case KindInternal:
			conns.Internal++
		case KindNode:
			conns.Nodes++
		case KindToken:
			conns.Tokens++
		case KindWorkload:
			conns.Workloads++
		}
	}
	return st, nil
}

// Sample is what the metrics store samples of the embedded server.
type Sample struct {
	// JetStream is false while JetStream does not run on the server;
	// Bytes and Messages are zero then.
	JetStream bool
	// Bytes and Messages are those of the streams the server stores a
	// replica of.
	Bytes    uint64
	Messages uint64
	// RouteServers is the number of other servers of the region the server
	// has a route to. NATS keeps several connections (a pool) to each, so
	// they are counted by server, not by connection.
	RouteServers int
}

// Sample reads the JetStream totals and the routes of the embedded server.
// Unlike Status it lists neither the streams nor the connections.
func (s *Server) Sample() (*Sample, error) {
	ns := s.server()
	out := &Sample{}
	jsz, err := ns.Jsz(&natsserver.JSzOptions{})
	if err != nil {
		return nil, err
	}
	if !jsz.Disabled {
		out.JetStream = true
		out.Bytes = jsz.Bytes
		out.Messages = jsz.Messages
	}
	routez, err := ns.Routez(nil)
	if err != nil {
		return nil, err
	}
	servers := map[string]bool{}
	for _, r := range routez.Routes {
		servers[r.RemoteID] = true
	}
	out.RouteServers = len(servers)
	return out, nil
}

// busStream converts the monitoring detail of a stream.
func busStream(sd *natsserver.StreamDetail, self string) *structs.BusStream {
	out := &structs.BusStream{
		Name:      sd.Name,
		Messages:  sd.State.Msgs,
		Bytes:     sd.State.Bytes,
		FirstSeq:  sd.State.FirstSeq,
		LastSeq:   sd.State.LastSeq,
		Consumers: sd.State.Consumers,
		Replicas:  1,
		Leader:    self,
	}
	if c := sd.Config; c != nil {
		out.Subjects = c.Subjects
		out.Replicas = max(c.Replicas, 1)
		out.Storage = c.Storage.String()
		out.Compression = c.Compression.String()
		out.MaxAge = c.MaxAge
		out.MaxBytes = c.MaxBytes
	}
	if sd.Cluster != nil {
		out.Leader = sd.Cluster.Leader
	}
	return out
}

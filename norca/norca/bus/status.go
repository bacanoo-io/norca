// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"errors"
	"net"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

// Status returns the status of the embedded server: its state, routes,
// JetStream and connections. While it does not run, the state and the error
// say why, and there are no routes, JetStream and connections.
func (s *Server) Status() (*structs.BusStatus, error) {
	st := &structs.BusStatus{
		Enabled:      true,
		State:        structs.BusStateRunning,
		Server:       s.config.ServerName,
		Cluster:      s.config.Region,
		Clustered:    s.Clustered(),
		ClusterPort:  s.config.ClusterPort,
		LeafNodePort: leafPort(s.config),
		TLS:          s.tlsEnabled(),
		Connections:  &structs.BusConnections{},
	}
	ns, err := s.running()
	if err != nil {
		st.State, st.Error = structs.BusStateStarting, err.Error()
		if !errors.Is(err, ErrStarting) {
			st.State = structs.BusStateFailed
		}
		return st, nil
	}
	s.nsLock.RLock()
	if s.problem != "" {
		st.State, st.Error = structs.BusStateDegraded, s.problem
	}
	s.nsLock.RUnlock()
	varz, err := ns.Varz(nil)
	if err != nil {
		return nil, err
	}
	st.ClientURL = ns.ClientURL()
	st.Started = varz.Start
	st.Connections.InMsgs, st.Connections.OutMsgs = varz.InMsgs, varz.OutMsgs
	st.Connections.InBytes, st.Connections.OutBytes = varz.InBytes, varz.OutBytes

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
		if jsz.Meta != nil {
			js.MetaLeader = jsz.Meta.Leader
			js.ClusterSize = jsz.Meta.Size
		} else {
			js.MetaLeader = s.config.ServerName
			js.ClusterSize = 1
		}
		for _, acc := range jsz.AccountDetails {
			for _, sd := range acc.Streams {
				js.StreamDetails = append(js.StreamDetails, busStream(&sd, s.config.ServerName))
			}
		}
		st.JetStream = js
	}

	connz, err := ns.Connz(&natsserver.ConnzOptions{Username: true, Limit: s.config.MaxConnections + ownConnections})
	if err != nil {
		return nil, err
	}
	conns := st.Connections
	if leafz, err := ns.Leafz(nil); err == nil {
		conns.Leaves = len(leafz.Leafs)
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
	ns, err := s.running()
	if err != nil {
		return nil, err
	}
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

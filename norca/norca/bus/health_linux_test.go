// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// smallDisk mounts a file system of 24 MiB, and returns a function that takes
// all but a few MiB of it and one that gives them back.
func smallDisk(t *testing.T) (dir string, fill, free func()) {
	t.Helper()
	dir = t.TempDir()
	if err := unix.Mount("tmpfs", dir, "tmpfs", 0, "size=24m"); err != nil {
		t.Skip("cannot mount a file system: ", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(dir, unix.MNT_DETACH) })
	other := filepath.Join(dir, "other")
	fill = func() { must.NoError(t, os.WriteFile(other, make([]byte, 18<<20), 0o600)) }
	free = func() { must.NoError(t, os.Remove(other)) }
	return dir, fill, free
}

func publish(t *testing.T, js jetstream.JetStream, size int) error {
	t.Helper()
	buf := make([]byte, size)
	_, _ = rand.Read(buf)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err := js.Publish(ctx, "e.a", buf)
	return err
}

func eventually(t *testing.T, what string, within time.Duration, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		err := fn()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func inState(s *Server, state string) func() error {
	return func() error {
		st, err := s.Status()
		if err == nil && st.State != state {
			err = errors.New("the state is " + st.State + " " + st.Error)
		}
		return err
	}
}

func testJetStream(t *testing.T, s *Server) jetstream.JetStream {
	t.Helper()
	nc, err := s.Connect()
	must.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	must.NoError(t, err)
	return js
}

// A stream that stopped because the disk was full works again once there is
// room, and the state of the bus says so meanwhile.
func TestBus_FullDisk(t *testing.T) {
	ci.Parallel(t)
	dir, fill, free := smallDisk(t)
	c := testConfig(t, "s1")
	c.StoreDir = filepath.Join(dir, "bus")
	s := startServer(t, c, newTestAuthz().authorize)
	js := testJetStream(t, s)
	_, err := js.CreateStream(t.Context(), jetstream.StreamConfig{Name: "E", Subjects: []string{"e.>"}})
	must.NoError(t, err)
	must.NoError(t, publish(t, js, 100))

	fill()
	for range 400 {
		if err = publish(t, js, 64<<10); err != nil {
			break
		}
	}
	must.Error(t, err)
	eventually(t, "the failure is not noticed", 3*healthInterval, inState(s, structs.BusStateDegraded))
	st, err := s.Status()
	must.NoError(t, err)
	must.StrContains(t, st.Error, "E")
	// Without room there is no restart.
	time.Sleep(2 * healthInterval)
	must.NoError(t, inState(s, structs.BusStateDegraded)())

	free()
	eventually(t, "the bus is not back", 6*healthInterval, inState(s, structs.BusStateRunning))
	eventually(t, "the stream is not back", healthInterval, func() error { return publish(t, js, 100) })
	stream, err := js.Stream(t.Context(), "E")
	must.NoError(t, err)
	_, err = stream.GetMsg(t.Context(), 1)
	must.NoError(t, err)
}

// In a cluster NATS stops all of JetStream on a server whose disk is full:
// the others go on, and the server is a part of the cluster again once there
// is room.
func TestBus_FullDiskCluster(t *testing.T) {
	ci.Parallel(t)
	dir, fill, free := smallDisk(t)
	var servers []*Server
	var addrs []string
	for _, name := range []string{"s1", "s2", "s3"} {
		c := testConfig(t, name)
		c.Clustered = true
		if name == "s1" {
			c.StoreDir = filepath.Join(dir, "bus")
		}
		servers = append(servers, startServer(t, c, newTestAuthz().authorize))
		addrs = append(addrs, net.JoinHostPort(c.BindAddr, strconv.Itoa(c.ClusterPort)))
	}
	for _, s := range servers {
		must.NoError(t, s.SetRoutes(addrs))
	}
	s1, js := servers[0], testJetStream(t, servers[1])
	eventually(t, "no JetStream", 30*time.Second, func() error { return errors.Join(s1.NotReady(), servers[1].NotReady()) })
	createStream(t, js, jetstream.StreamConfig{Name: "E", Subjects: []string{"e.>"}, Replicas: 3})
	must.NoError(t, publish(t, js, 100))

	fill()
	eventually(t, "the failure is not noticed", 60*time.Second, func() error {
		_ = publish(t, js, 64<<10)
		return inState(s1, structs.BusStateDegraded)()
	})
	eventually(t, "the others do not go on", 30*time.Second, func() error { return publish(t, js, 100) })

	free()
	eventually(t, "the bus is not back", 6*healthInterval, inState(s1, structs.BusStateRunning))
	eventually(t, "the replica is not back", 60*time.Second, func() error {
		stream, err := js.Stream(t.Context(), "E")
		if err != nil {
			return err
		}
		info := stream.CachedInfo().Cluster
		for _, p := range info.Replicas {
			if !p.Current || p.Offline {
				return errors.New("the replica on " + p.Name + " is behind")
			}
		}
		return s1.NotReady()
	})
	must.NoError(t, publish(t, js, 100))
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// A server whose bus needs long for its store starts, leads and takes jobs;
// what needs the bus says why it does not work, and works once the bus runs.
func TestServer_StartsBeforeBus(t *testing.T) {
	ci.Parallel(t)

	// A stream in the store is read from a pipe that gives nothing yet.
	var pipe string
	s, cleanup := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.NumSchedulers = 0
		dir := filepath.Join(c.Bus.StoreDir, "jetstream", bus.AccountName, "streams", "SLOW")
		must.NoError(t, os.MkdirAll(dir, 0o700))
		pipe = filepath.Join(dir, "meta.inf")
		must.NoError(t, unix.Mkfifo(pipe, 0o600))
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)

	job := mock.Job()
	req := &structs.JobRegisterRequest{Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, new(structs.JobRegisterResponse)))

	st, err := s.busStatus()
	must.NoError(t, err)
	must.Eq(t, structs.BusStateStarting, st.State)

	put := &structs.ConsulKVPutRequest{Key: "app", Value: []byte("v"),
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default"}}
	must.ErrorContains(t, msgpackrpc.CallWithCodec(codec, structs.ConsulKVPutRPCMethod, put, new(structs.ConsulKVWriteResponse)), "still starting")
	report := &structs.MetricsReportRequest{
		Target:       structs.MetricsTarget{Job: job.ID, Group: job.TaskGroups[0].Name},
		Values:       map[string]float64{"depth": 1},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}
	must.ErrorContains(t, msgpackrpc.CallWithCodec(codec, "Metrics.Report", report, new(structs.MetricsReportResponse)), "still starting")
	must.ErrorContains(t, s.withCDCJetStream(func(context.Context, jetstream.JetStream) error { return nil }), "still starting")
	_, err = s.exportConsulKV(t.Context())
	must.ErrorIs(t, err, bus.ErrStarting)

	f, err := os.OpenFile(pipe, os.O_WRONLY, 0)
	must.NoError(t, err)
	must.NoError(t, f.Close())
	waitBus(t, func() (bool, error) {
		err := msgpackrpc.CallWithCodec(codec, structs.ConsulKVPutRPCMethod, put, new(structs.ConsulKVWriteResponse))
		return err == nil, err
	})
	export, err := s.exportConsulKV(t.Context())
	must.NoError(t, err)
	must.NotNil(t, export.Entry("default", consulkv.DefaultPath, "app"))
	waitBus(t, func() (bool, error) {
		time.Sleep(structs.MetricsReportRetryAfterSeconds * time.Second)
		err := msgpackrpc.CallWithCodec(codec, "Metrics.Report", report, new(structs.MetricsReportResponse))
		return err == nil, err
	})
}

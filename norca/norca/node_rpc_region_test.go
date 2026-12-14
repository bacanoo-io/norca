// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// nodeRPCRegionErr is the text a node RPC refused for another region
// carries: the error of every request for another region.
const nodeRPCRegionErr = "is not served here: every region is its own cluster"

// regionTestCerts holds a CA and writes certificates signed by it for the
// two-region tests of node RPCs.
type regionTestCerts struct {
	dir   string
	caPEM string
	caKey string
}

func newRegionTestCerts(t *testing.T) regionTestCerts {
	t.Helper()
	caPEM, caKey, err := tlsutil.GenerateCA(tlsutil.CAOpts{
		Name:               "Norca Region Test CA",
		Country:            "ZZ",
		Days:               5,
		Organization:       "Norca",
		OrganizationalUnit: "Test",
	})
	must.NoError(t, err)
	c := regionTestCerts{dir: t.TempDir(), caPEM: caPEM, caKey: caKey}
	must.NoError(t, os.WriteFile(filepath.Join(c.dir, "ca.pem"), []byte(caPEM), 0600))
	return c
}

// tlsConfig writes a certificate named name (common name and DNS name, with
// localhost) and returns a TLS configuration with verify_server_hostname
// that uses it.
func (c regionTestCerts) tlsConfig(t *testing.T, name string) *config.TLSConfig {
	t.Helper()
	signer, err := tlsutil.ParseSigner(c.caKey)
	must.NoError(t, err)
	pem, key, err := tlsutil.GenerateCert(tlsutil.CertOpts{
		Signer:      signer,
		CA:          c.caPEM,
		Name:        name,
		Days:        5,
		DNSNames:    []string{name, "localhost"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	})
	must.NoError(t, err)
	base := filepath.Join(c.dir, name)
	must.NoError(t, os.WriteFile(base+".pem", []byte(pem), 0600))
	must.NoError(t, os.WriteFile(base+".key", []byte(key), 0600))
	return &config.TLSConfig{
		EnableRPC:            true,
		VerifyServerHostname: true,
		CAFile:               filepath.Join(c.dir, "ca.pem"),
		CertFile:             base + ".pem",
		KeyFile:              base + ".key",
	}
}

// startRegionServer starts a server of the region. tlsConf is its TLS
// configuration, or nil for none.
func startRegionServer(t *testing.T, region string, tlsConf *config.TLSConfig) *Server {
	t.Helper()
	s, cleanup := TestServer(t, func(c *Config) {
		c.Region = region
		c.NumSchedulers = 0
		if tlsConf != nil {
			c.TLSConfig = tlsConf
		}
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	return s
}

func nodeInState(t *testing.T, s *Server, nodeID string) bool {
	t.Helper()
	node, err := s.State().NodeByID(nil, nodeID)
	must.NoError(t, err)
	return node != nil
}

// TestNodeRPCRegion_TLS checks that the RPCs of a node stay in its region
// with mTLS and verify_server_hostname: a request naming another region is
// refused, and a connection with a certificate of another region is refused,
// whether of a client or a server.
func TestNodeRPCRegion_TLS(t *testing.T) {
	ci.Parallel(t)

	certs := newRegionTestCerts(t)
	alpha := startRegionServer(t, "alpha", certs.tlsConfig(t, "server.alpha.norca"))
	clientTLS := certs.tlsConfig(t, "client.alpha.norca")

	register := func(t *testing.T, tlsConf *config.TLSConfig, region string) (string, error) {
		t.Helper()
		node := mock.Node()
		codec := rpcClientWithTLS(t, alpha, tlsConf)
		defer codec.Close()
		req := &structs.NodeRegisterRequest{
			Node:         node,
			WriteRequest: structs.WriteRequest{Region: region},
		}
		var resp structs.NodeUpdateResponse
		return node.ID, msgpackrpc.CallWithCodec(codec, "Node.Register", req, &resp)
	}

	t.Run("register in the own region", func(t *testing.T) {
		nodeID, err := register(t, clientTLS, "alpha")
		must.NoError(t, err)
		must.True(t, nodeInState(t, alpha, nodeID))
	})

	t.Run("register naming another region", func(t *testing.T) {
		nodeID, err := register(t, clientTLS, "beta")
		must.ErrorContains(t, err, nodeRPCRegionErr)
		must.False(t, nodeInState(t, alpha, nodeID))
	})

	for _, name := range []string{"client.beta.norca", "server.beta.norca"} {
		t.Run("certificate "+name, func(t *testing.T) {
			nodeID, err := register(t, certs.tlsConfig(t, name), "alpha")
			must.Error(t, err)
			must.False(t, nodeInState(t, alpha, nodeID))
		})
	}

	t.Run("update status naming another region", func(t *testing.T) {
		node := mock.Node()
		var regResp structs.NodeUpdateResponse
		must.NoError(t, alpha.RPC("Node.Register", &structs.NodeRegisterRequest{
			Node:         node,
			WriteRequest: structs.WriteRequest{Region: "alpha"},
		}, &regResp))

		codec := rpcClientWithTLS(t, alpha, clientTLS)
		defer codec.Close()
		req := &structs.NodeUpdateStatusRequest{
			NodeID:       node.ID,
			Status:       structs.NodeStatusDown,
			WriteRequest: structs.WriteRequest{Region: "beta", AuthToken: node.SecretID},
		}
		var resp structs.NodeUpdateResponse
		err := msgpackrpc.CallWithCodec(codec, "Node.UpdateStatus", req, &resp)
		must.ErrorContains(t, err, nodeRPCRegionErr)

		out, err := alpha.State().NodeByID(nil, node.ID)
		must.NoError(t, err)
		must.NotNil(t, out)
		must.NotEq(t, structs.NodeStatusDown, out.Status)
	})
}

// TestNodeRPCRegion_Plain checks that without TLS too a node RPC naming
// another region is refused by the server it reaches: the rule is about
// regions, not certificates. A client whose region does not match the
// servers it was pointed at gets the error instead of registering.
func TestNodeRPCRegion_Plain(t *testing.T) {
	ci.Parallel(t)

	alpha := startRegionServer(t, "alpha", nil)

	codec := rpcClient(t, alpha)
	defer codec.Close()

	node := mock.Node()
	req := &structs.NodeRegisterRequest{
		Node:         node,
		WriteRequest: structs.WriteRequest{Region: "beta"},
	}
	var resp structs.NodeUpdateResponse
	err := msgpackrpc.CallWithCodec(codec, "Node.Register", req, &resp)
	must.ErrorContains(t, err, structs.RegionNotServedMsg("beta"))
	must.False(t, nodeInState(t, alpha, node.ID))

	req.Region = "alpha"
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.Register", req, &resp))
	must.True(t, nodeInState(t, alpha, node.ID))

	// Another node RPC of the registered node, naming beta.
	allocsReq := &structs.NodeSpecificRequest{
		NodeID:       node.ID,
		SecretID:     node.SecretID,
		QueryOptions: structs.QueryOptions{Region: "beta", AuthToken: node.SecretID},
	}
	var allocsResp structs.NodeClientAllocsResponse
	err = msgpackrpc.CallWithCodec(codec, "Node.GetClientAllocs", allocsReq, &allocsResp)
	must.ErrorContains(t, err, nodeRPCRegionErr)
}

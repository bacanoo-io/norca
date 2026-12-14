// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// The regions are the own region only: every region is its own cluster, and
// a server knows no other.
func TestRegions_OwnOnly(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) {
		c.Region = "region1"
	})
	defer cleanupS1()
	s2, cleanupS2 := TestServer(t, func(c *Config) {
		c.Region = "region2"
	})
	defer cleanupS2()

	// The join fails: the servers of another region are refused.
	_, err := s1.Join([]string{fmt.Sprintf("127.0.0.1:%d", s2.config.SerfConfig.MemberlistConfig.BindPort)})
	must.Error(t, err)

	for _, s := range []*Server{s1, s2} {
		var out []string
		must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, s), "Region.List", &structs.GenericRequest{}, &out))
		must.Eq(t, []string{s.Region()}, out)
	}
}

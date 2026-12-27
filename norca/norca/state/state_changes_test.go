// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The event of a change finds the change in the state: the event broker reads
// the new rights of a token from it when a policy was written.
func TestTxn_EventsAfterCommit(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()
	broker, err := s.EventBroker()
	must.NoError(t, err)

	write := func(index uint64) {
		policy := &structs.ACLPolicy{Name: "p", Rules: `node { policy = "read" }`}
		policy.SetHash()
		must.NoError(t, s.UpsertACLPolicies(structs.ACLPolicyUpsertRequestType, index, []*structs.ACLPolicy{policy}))
	}
	write(10)
	// Buffered, so that the broker never waits for the test.
	read := make(chan uint64, 300)
	sub, _, err := broker.SubscribeWithACLCheck(&stream.SubscribeRequest{
		Token:  "t",
		Topics: map[structs.Topic][]string{structs.TopicNode: {"*"}},
		ResolveACL: func(string) (*acl.ACL, *time.Time, error) {
			policy, err := s.ACLPolicyByName(nil, "p")
			if err != nil {
				return nil, nil, err
			}
			read <- policy.ModifyIndex
			return acl.ManagementACL, nil, nil
		},
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()
	// The subscription, and the policy from before if its event is handled only
	// now.
	time.Sleep(100 * time.Millisecond)
	for len(read) > 0 {
		<-read
	}

	// The broker is free each time, so it reads the state at once.
	for index := uint64(11); index < 211; index++ {
		write(index)
		select {
		case got := <-read:
			must.Eq(t, index, got)
		case <-time.After(10 * time.Second):
			t.Fatal("the broker did not read the policy again")
		}
	}
}

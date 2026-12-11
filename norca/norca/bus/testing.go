// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"context"
	"errors"
	"fmt"
	"time"

	testing "github.com/mitchellh/go-testing-interface"
	"github.com/nats-io/nats.go/jetstream"
)

// testPublishWait bounds TestPublish: the wait for the links, the connection
// and the interest, and then the tries of the publish.
const testPublishWait = 3 * time.Minute

// testPublishTry bounds one try of the publish of TestPublish.
const testPublishTry = 5 * time.Second

// TestPublish publishes data on subject for a test, through js, a JetStream of
// a connection of s.ConnectFederation, and returns the acknowledgement. It
// publishes once s is ready for it:
//
//   - s has at least links federation links. A link of a spoke comes with the
//     reload of the bus that sets its remote, and a reload closes the
//     connections the bus authenticated, this one too;
//   - the connection is connected: a connection the reload closed has
//     reconnected;
//   - the account FEDERATION of s has interest in subject: the stream that
//     takes it has its subscription on s, or, when its leader is another
//     server of the region, the route of that server brought it.
//
// A publish can still meet a reload, which closes the connection: the stream
// may store the message while its acknowledgement is lost, or never get it.
// So it is tried again, with the same message ID (Nats-Msg-Id), until it is
// acknowledged: the stream stores the message once, and acknowledges a repeat
// within its duplicate window as a duplicate with the sequence of the first.
// An answer of the JetStream API that is an error is not tried again.
func TestPublish(t testing.T, s *Server, js jetstream.JetStream, subject string, data []byte, links int) *jetstream.PubAck {
	t.Helper()
	deadline := time.Now().Add(testPublishWait)
	nc := js.Conn()
	ready := func() error {
		if got := len(s.FederationLinks()); got < links {
			return fmt.Errorf("%d federation links, want %d", got, links)
		}
		if !nc.IsConnected() {
			return fmt.Errorf("the connection is %v", nc.Status())
		}
		acc, err := s.server().LookupAccount(FederationAccountName)
		if err != nil {
			return err
		}
		if !acc.SubscriptionInterest(subject) {
			return fmt.Errorf("no interest in %s", subject)
		}
		return nil
	}
	for err := ready(); err != nil; err = ready() {
		if time.Now().After(deadline) {
			t.Fatalf("publishing to %s: not ready: %v", subject, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	id, err := randomToken()
	if err != nil {
		t.Fatalf("publishing to %s: %v", subject, err)
	}
	for {
		ctx, cancel := context.WithTimeout(context.Background(), testPublishTry)
		ack, err := js.Publish(ctx, subject, data, jetstream.WithMsgID(id))
		cancel()
		var answer *jetstream.APIError
		switch {
		case err == nil:
			return ack
		case errors.As(err, &answer):
			t.Fatalf("publishing to %s: %v", subject, err)
		case time.Now().After(deadline):
			t.Fatalf("publishing to %s: no acknowledgement: %v", subject, err)
		}
		t.Logf("publishing to %s got no acknowledgement, trying again with the same message ID: %v", subject, err)
		time.Sleep(50 * time.Millisecond)
	}
}

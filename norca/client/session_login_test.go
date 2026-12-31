// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// A lookup that asks the servers takes nothing from the cache, however long that is good for
// others, and has no answer when no server has one.
func TestClient_ACL_AskServers(t *testing.T) {
	ci.Parallel(t)
	s, root, c, conn := startACLClient(t)
	c.UpdateConfig(func(c *config.Config) { c.ACLTokenTTL, c.ACLPolicyTTL, c.ACLRoleTTL = time.Hour, time.Hour, time.Hour })

	direct, ofRole := mock.ACLPolicy(), mock.ACLPolicy()
	role, token := mock.ACLRole(), mock.ACLToken()
	role.Policies = []*structs.ACLRolePolicyLink{{Name: ofRole.Name}}
	token.Policies, token.Roles = []string{direct.Name}, []*structs.ACLTokenRoleLink{{ID: role.ID}}
	index := uint64(100)
	store := func(directRules, roleRules string) {
		t.Helper()
		index += 10
		direct := &structs.ACLPolicy{Name: direct.Name, Rules: directRules}
		ofRole := &structs.ACLPolicy{Name: ofRole.Name, Rules: roleRules}
		direct.SetHash()
		ofRole.SetHash()
		must.NoError(t, s.State().UpsertACLPolicies(structs.MsgTypeTestSetup, index, []*structs.ACLPolicy{direct, ofRole}))
	}
	store(mock.NodePolicy(acl.PolicyRead), mock.AgentPolicy(acl.PolicyRead))
	must.NoError(t, s.State().UpsertACLRoles(structs.MsgTypeTestSetup, 150, []*structs.ACLRole{role}, false))
	must.NoError(t, s.State().UpsertACLTokens(structs.MsgTypeTestSetup, 151, []*structs.ACLToken{token}))

	type rights struct{ node, agent bool }
	resolve := func(from aclSource) rights {
		t.Helper()
		aclObj, _, err := c.resolveTokenAndACL(token.SecretID, from)
		must.NoError(t, err)
		return rights{node: aclObj.AllowNodeRead(), agent: aclObj.AllowAgentRead()}
	}
	must.Eq(t, rights{true, true}, resolve(cacheFirst))

	index = 200
	none := mock.NamespacePolicy("other", acl.PolicyRead, nil)
	store(none, mock.AgentPolicy(acl.PolicyRead))
	must.Eq(t, rights{false, true}, resolve(askServers))
	must.Eq(t, rights{false, true}, resolve(cacheFirst)) // the others get the new answer too
	role = role.Copy()
	role.Policies = []*structs.ACLRolePolicyLink{{Name: direct.Name}}
	role.SetHash()
	must.NoError(t, s.State().UpsertACLRoles(structs.MsgTypeTestSetup, 220, []*structs.ACLRole{role}, false))
	must.Eq(t, rights{false, true}, resolve(cacheFirst))
	must.Eq(t, rights{false, false}, resolve(askServers))

	conn.off.Store(true)
	resolve(cacheFirst)
	_, _, err := c.resolveTokenAndACL(token.SecretID, askServers)
	must.ErrorIs(t, err, noServersErr)
	conn.off.Store(false)

	// Nothing but the token itself is asked for if it is a management token.
	management := mock.ACLManagementToken()
	must.NoError(t, s.State().UpsertACLTokens(structs.MsgTypeTestSetup, 230, []*structs.ACLToken{management}))
	for _, token := range []*structs.ACLToken{token, management} {
		_, _, err = c.resolveTokenAndACL(token.SecretID, askServers)
		must.NoError(t, err)
		deleteToken(t, s, root, token)
		_, _, err = c.resolveTokenAndACL(token.SecretID, cacheFirst)
		must.NoError(t, err)
		_, _, err = c.resolveTokenAndACL(token.SecretID, askServers)
		must.EqError(t, err, structs.ErrPermissionDenied.Error())
	}
}

// Only the leader is sure to know each token: another server can be behind, as after its start.
func TestClient_ACL_AskServers_Leader(t *testing.T) {
	ci.Parallel(t)
	s, _, c, _ := startACLClient(t)
	calls := &staleCalls{RPCHandler: s, stale: map[string]bool{}}
	c.UpdateConfig(func(c *config.Config) { c.RPCHandler = calls })

	policy, role, token := mock.ACLPolicy(), mock.ACLRole(), mock.ACLToken()
	role.Policies = []*structs.ACLRolePolicyLink{{Name: policy.Name}}
	token.Policies, token.Roles = nil, []*structs.ACLTokenRoleLink{{ID: role.ID}}
	must.NoError(t, s.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 100, []*structs.ACLPolicy{policy}))
	must.NoError(t, s.State().UpsertACLRoles(structs.MsgTypeTestSetup, 101, []*structs.ACLRole{role}, false))
	must.NoError(t, s.State().UpsertACLTokens(structs.MsgTypeTestSetup, 102, []*structs.ACLToken{token}))

	c.UpdateConfig(func(c *config.Config) { c.ACLTokenTTL, c.ACLPolicyTTL, c.ACLRoleTTL = time.Hour, time.Hour, time.Hour })
	for _, from := range []aclSource{cacheFirst, askServers} { // the second one finds all in the cache
		clear(calls.stale)
		want := from == cacheFirst
		_, _, err := c.resolveTokenAndACL(token.SecretID, from)
		must.NoError(t, err)
		must.Eq(t, map[string]bool{"ACL.WhoAmI": want, structs.ACLGetRolesByIDRPCMethod: want, "ACL.GetPolicies": want}, calls.stale)
	}
}

// staleCalls notes which lookups for a token may be answered by any server.
type staleCalls struct {
	config.RPCHandler
	stale map[string]bool // only of the calls that the test makes itself
}

func (s *staleCalls) RPC(method string, args, reply any) error {
	if query, ok := args.(structs.RPCInfo); ok && strings.HasPrefix(method, "ACL.") {
		s.stale[method] = query.AllowStaleRead()
	}
	return s.RPCHandler.RPC(method, args, reply)
}

func TestWatchLogin(t *testing.T) {
	const interval = 40 * time.Second
	run := func(name string, test func(t *testing.T, ctx context.Context, ended chan error)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// synctest fails if a goroutine is left after the end of ctx
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				test(t, ctx, make(chan error, 10))
			})
		})
	}
	reason := errors.New("the right is lost")

	run("each check comes in time", func(t *testing.T, ctx context.Context, ended chan error) {
		checks := make(chan time.Time)
		go watchLogin(ctx, interval, nil, func() error { checks <- time.Now(); return nil }, func(why error) { ended <- why })
		last := time.Now()
		for range 200 {
			now := <-checks
			must.Between(t, interval/2, now.Sub(last), interval)
			last = now
		}
		must.Eq(t, 0, len(ended))
	})
	run("sessions that begin together do not ask together", func(t *testing.T, ctx context.Context, ended chan error) {
		start := time.Now()
		perSecond := map[int]int{}
		checks := make(chan struct{})
		for range 400 {
			go watchLogin(ctx, interval, nil, func() error { checks <- struct{}{}; return nil }, func(why error) { ended <- why })
		}
		for range 400 {
			<-checks
			perSecond[int(time.Since(start)/time.Second)]++
		}
		for second, n := range perSecond {
			must.Less(t, 100, n, must.Sprintf("in second %d", second)) // about 20
		}
	})
	run("one end, and no check after it", func(t *testing.T, ctx context.Context, ended chan error) {
		checks := 0
		go watchLogin(ctx, interval, nil, func() error {
			if checks++; checks < 3 {
				return nil
			}
			return reason
		}, func(why error) { ended <- why })
		must.EqError(t, <-ended, reason.Error())
		time.Sleep(time.Hour)
		must.Eq(t, 3, checks)
		must.Eq(t, 0, len(ended))
	})
	run("expiry while no server answers", func(t *testing.T, ctx context.Context, ended chan error) {
		start := time.Now()
		expires := start.Add(time.Hour)
		answer := make(chan struct{})
		defer close(answer)
		go watchLogin(ctx, interval, &expires, func() error { <-answer; return nil }, func(why error) { ended <- why })
		must.ErrorIs(t, <-ended, errLoginExpired)
		must.Eq(t, time.Hour+loginExpiryLeeway, time.Since(start))
	})
	run("nothing is checked after the expiry", func(t *testing.T, ctx context.Context, ended chan error) {
		expires := time.Now().Add(time.Hour)
		checks := 0
		go watchLogin(ctx, interval, &expires, func() error { checks++; return nil }, func(why error) { ended <- why })
		must.ErrorIs(t, <-ended, errLoginExpired)
		before := checks
		time.Sleep(time.Hour)
		must.Eq(t, before, checks)
		must.Eq(t, 0, len(ended))
	})
	run("an answer that comes after the session", func(t *testing.T, _ context.Context, ended chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		answer := make(chan error)
		go watchLogin(ctx, interval, nil, func() error { return <-answer }, func(why error) { ended <- why })
		time.Sleep(time.Minute)
		cancel()
		answer <- reason
		synctest.Wait()
		must.Eq(t, 0, len(ended))
	})
	run("no expiry after the session", func(t *testing.T, _ context.Context, ended chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		expires := time.Now().Add(time.Hour)
		go watchLogin(ctx, interval, &expires, func() error { return nil }, func(why error) { ended <- why })
		time.Sleep(time.Minute)
		cancel()
		time.Sleep(2 * time.Hour)
		must.Eq(t, 0, len(ended))
	})
	run("without ACLs", func(t *testing.T, ctx context.Context, ended chan error) {
		a := &Allocations{loginCheckInterval: interval} // a check would need its client
		a.watchLogin(ctx, execLogin, nil, "", "", nil, func(why error) { ended <- why })
		time.Sleep(time.Hour)
		must.Eq(t, 0, len(ended))
	})
}

// A session has one end: the exit code of the command, or the reason why Norca ended it.
func TestExecStream_OneEnd(t *testing.T) {
	ci.Parallel(t)
	exit := drivers.NewExecStreamingResponseExit(0)
	messages := func(sent *bytes.Buffer) (n int) {
		decoder := codec.NewDecoder(sent, structs.MsgpackHandle)
		for sent.Len() > 0 {
			must.NoError(t, decoder.Decode(&cstructs.StreamErrWrapper{}))
			n++
		}
		return n
	}

	var sent bytes.Buffer
	stream := newExecStream(nil, codec.NewEncoder(&sent, structs.MsgpackHandle), func() {})
	must.NoError(t, stream.Send(exit))
	must.True(t, stream.hasExited())
	stream.tellEnd(errLoginExpired, nil)
	must.Eq(t, 1, messages(&sent))

	stream = newExecStream(nil, codec.NewEncoder(&sent, structs.MsgpackHandle), func() {})
	stream.tellEnd(errLoginExpired, nil)
	stream.tellEnd(errLoginTokenGone, nil)
	must.Error(t, stream.Send(exit))
	must.False(t, stream.hasExited())
	must.Eq(t, 1, messages(&sent))
}

// The command ends at once, and the user who takes nothing does not hold up the end.
func TestEndExec_UserTakesNothing(t *testing.T) {
	ci.Parallel(t)
	user, conn := net.Pipe()
	defer user.Close()
	stream := newExecStream(nil, codec.NewEncoder(conn, structs.MsgpackHandle), func() {})
	sent := make(chan error, 1)
	go func() { sent <- stream.Send(&drivers.ExecTaskStreamingResponseMsg{}) }()
	_, err := user.Read(make([]byte, 1)) // the rest of the message is stuck
	must.NoError(t, err)

	ctx, cancel := context.WithCancelCause(t.Context())
	waited := make(chan int, 1)
	endExec(conn, stream, func(why error) { cancel(why); waited <- len(sent) }, errLoginExpired, 50*time.Millisecond)
	must.ErrorIs(t, context.Cause(ctx), errLoginExpired)
	must.Eq(t, 0, <-waited, must.Sprint("the command waited for the user"))
	must.Error(t, <-sent)
}

// loginServers passes the calls of a client to a server, and answers none while it is off.
type loginServers struct {
	config.RPCHandler
	off     atomic.Bool
	refused atomic.Int64 // calls for a token while it was off
}

func (s *loginServers) RPC(method string, args, reply any) error {
	if !s.off.Load() {
		return s.RPCHandler.RPC(method, args, reply)
	}
	if method == "ACL.WhoAmI" {
		s.refused.Add(1)
	}
	return noServersErr
}

// An open session ends when its user can start no new one, on the node itself.
func TestSession_EndsWithItsLogin(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name         string
		capabilities []string
		isolation    drivers.FSIsolation
		request      func(b *consoleBench, token string) any
		prefix       string // of the reason; the command for the console adds its own
		record       string // what the log has of an end
	}{
		{"Allocations.Exec", []string{acl.NamespaceCapabilityAllocExec, acl.NamespaceCapabilityAllocNodeExec}, drivers.FSIsolationNone,
			func(b *consoleBench, token string) any {
				return &cstructs.AllocExecRequest{AllocID: b.alloc.ID, Task: b.task, Cmd: []string{"cat"},
					QueryOptions: b.request(token).QueryOptions}
			}, "the session has ended: ", "task exec session ended with an error"},
		{"Allocations.Console", []string{acl.NamespaceCapabilityVMConsole}, "",
			func(b *consoleBench, token string) any { return b.request(token) }, "", `"phase":"end"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newConsoleBenchWith(t, &consoleDriver{isolation: tc.isolation}, func(c *config.Config) {
				// What is cached holds for longer than the test
				c.ACLTokenTTL, c.ACLPolicyTTL, c.ACLRoleTTL = time.Hour, time.Hour, time.Hour
			})
			servers := &loginServers{RPCHandler: b.server}
			b.client.UpdateConfig(func(c *config.Config) { c.RPCHandler = servers })
			b.client.endpoints.Allocations.loginCheckInterval = 100 * time.Millisecond
			handler, err := b.client.StreamingRpcHandler(tc.name)
			must.NoError(t, err)
			store := b.server.State()
			next := func() uint64 {
				index, err := store.LatestIndex()
				must.NoError(t, err)
				return index + 1
			}
			setPolicy := func(name string, job *structs.JobACL, capabilities ...string) {
				t.Helper()
				policy := &structs.ACLPolicy{Name: name, Rules: namespaceRules("default", capabilities...), JobACL: job}
				policy.SetHash()
				must.NoError(t, store.UpsertACLPolicies(structs.MsgTypeTestSetup, next(), []*structs.ACLPolicy{policy}))
			}
			mustEcho := func(user *consoleUser, text string) {
				t.Helper()
				user.write(text)
				got, rpcErr := user.next()
				must.Nil(t, rpcErr)
				must.Eq(t, text, got)
			}
			open := func(token string) *consoleUser {
				t.Helper()
				user := openConsole(t, handler, tc.request(b, token))
				got, rpcErr := user.next()
				must.Nil(t, rpcErr)
				must.Eq(t, "login: ", got)
				mustEcho(user, "ls")
				return user
			}
			mustEnd := func(user *consoleUser, reason string) {
				t.Helper()
				_, rpcErr := user.next()
				must.NotNil(t, rpcErr)
				must.StrHasPrefix(t, tc.prefix+reason, rpcErr.Message)
				must.Eq(t, http.StatusForbidden, *rpcErr.Code)
				<-user.ended
			}
			newToken := func(policy string) *structs.ACLToken {
				setPolicy(policy, nil, tc.capabilities...)
				return mock.CreateToken(t, store, next(), []string{policy})
			}

			all := open(newToken("all").SecretID)
			root := open(b.root.SecretID)

			token := newToken("deleted")
			user := open(token.SecretID)
			deleteToken(t, b.server, b.root, token)
			mustEnd(user, "the ACL token was deleted or is no longer valid")

			for i := range tc.capabilities {
				name := fmt.Sprintf("without-%d", i)
				user = open(newToken(name).SecretID)
				setPolicy(name, nil, slices.Delete(slices.Clone(tc.capabilities), i, i+1)...)
				mustEnd(user, "the ACL token has no right to the session any more: Permission denied")
			}

			role := &structs.ACLRole{ID: uuid.Generate(), Name: "role", Policies: []*structs.ACLRolePolicyLink{{Name: "all"}}}
			role.SetHash()
			must.NoError(t, store.UpsertACLRoles(structs.MsgTypeTestSetup, next(), []*structs.ACLRole{role}, false))
			token = mock.ACLToken()
			token.Policies, token.Roles = nil, []*structs.ACLTokenRoleLink{{ID: role.ID}}
			must.NoError(t, store.UpsertACLTokens(structs.MsgTypeTestSetup, next(), []*structs.ACLToken{token}))
			user = open(token.SecretID)
			must.NoError(t, store.DeleteACLRolesByID(structs.MsgTypeTestSetup, next(), []string{role.ID}))
			mustEnd(user, "the ACL token has no right to the session any more")

			token = mock.ACLManagementToken()
			expires := time.Now().Add(loginExpiryLeeway + time.Second)
			token.ExpirationTime = &expires
			must.NoError(t, store.UpsertACLTokens(structs.MsgTypeTestSetup, next(), []*structs.ACLToken{token}))
			mustEnd(open(token.SecretID), "the ACL token has expired")

			// Without an answer the session goes on, and the next answer counts.
			token = newToken("away")
			user = open(token.SecretID)
			servers.off.Store(true)
			deleteToken(t, b.server, b.root, token)
			seen := servers.refused.Load()
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return servers.refused.Load() > seen+10 }),
				wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
			mustEcho(user, "still here")
			servers.off.Store(false)
			mustEnd(user, "the ACL token was deleted or is no longer valid")

			mustEcho(all, "still here")
			setPolicy("ops-policy", &structs.JobACL{Namespace: "default", JobID: b.alloc.JobID}, acl.NamespaceCapabilityReadJob)
			mustEnd(all, "the ACL token has no right to the session any more: Permission denied: allocation")
			mustEcho(root, "still here")

			ends := 0
			for line := range strings.Lines(b.log.String()) {
				if strings.Contains(line, tc.record) && strings.Contains(line, tc.prefix+"the ACL token ") {
					ends++
				}
			}
			must.Eq(t, 5+len(tc.capabilities), ends)
		})
	}
}

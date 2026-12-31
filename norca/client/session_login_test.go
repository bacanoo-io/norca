// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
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
	"github.com/bacanoo-io/norca/norca/testutil"
)

// cacheForAnHour lets a client keep what it knows of a token for longer than a test.
func cacheForAnHour(c *config.Config) {
	c.ACLTokenTTL, c.ACLPolicyTTL, c.ACLRoleTTL = time.Hour, time.Hour, time.Hour
}

// A lookup that asks the servers takes nothing from the cache, however long that is good for
// others, and has no answer when no server has one.
func TestClient_ACL_AskServers(t *testing.T) {
	ci.Parallel(t)
	s, root, c, conn := startACLClient(t, cacheForAnHour)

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
	calls := &staleCalls{stale: map[string]bool{}}
	s, _, c, _ := startACLClient(t, cacheForAnHour, func(c *config.Config) {
		calls.RPCHandler = c.RPCHandler
		c.RPCHandler = calls
	})

	policy, role, token := mock.ACLPolicy(), mock.ACLRole(), mock.ACLToken()
	role.Policies = []*structs.ACLRolePolicyLink{{Name: policy.Name}}
	token.Policies, token.Roles = nil, []*structs.ACLTokenRoleLink{{ID: role.ID}}
	must.NoError(t, s.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 100, []*structs.ACLPolicy{policy}))
	must.NoError(t, s.State().UpsertACLRoles(structs.MsgTypeTestSetup, 101, []*structs.ACLRole{role}, false))
	must.NoError(t, s.State().UpsertACLTokens(structs.MsgTypeTestSetup, 102, []*structs.ACLToken{token}))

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

// maxLoginAnswer is how long the servers can take for each check of a session that ends within a minute.
const maxLoginAnswer = 12 * time.Second

func TestDefaultLoginTimes(t *testing.T) {
	ci.Parallel(t)
	times := defaultLoginTimes
	must.LessEq(t, time.Minute, times.interval+maxLoginAnswer+times.again+maxLoginAnswer)
}

// loginAnswers is what the checks of a test answer, one after the other, and the last one again.
type loginAnswers struct {
	answers []error
	asked   atomic.Int64
}

func (a *loginAnswers) check() error {
	n := int(a.asked.Add(1))
	return a.answers[min(n, len(a.answers))-1]
}

func TestLoginWatch(t *testing.T) {
	times := defaultLoginTimes
	const never = 1000 * time.Hour
	run := func(name string, test func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// synctest fails if a goroutine is left after the end of ctx
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ended := make(chan error, 10)
				test(t, ctx, &loginWatch{loginTimes: times, now: time.Now, check: (&loginAnswers{answers: []error{nil}}).check,
					end: func(why error) { ended <- why }, logger: hclog.NewNullLogger()}, ended)
			})
		})
	}
	expiresIn := func(w *loginWatch, d time.Duration) {
		expires := time.Now().Add(d)
		w.expires = &expires
	}
	refusal := &loginEnd{"the right is lost"}

	run("each check comes in time", func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
		checks := make(chan time.Time)
		w.check = func() error { checks <- time.Now(); return nil }
		go w.run(ctx)
		last := time.Now()
		for range 200 {
			now := <-checks
			must.Between(t, times.interval/2, now.Sub(last), times.interval)
			last = now
		}
		must.Eq(t, 0, len(ended))
	})
	run("sessions that begin together do not ask together", func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
		start := time.Now()
		perSecond := map[int]int{}
		checks := make(chan struct{})
		w.check = func() error { checks <- struct{}{}; return nil }
		for range 400 {
			go w.run(ctx)
		}
		for range 400 {
			<-checks
			perSecond[int(time.Since(start)/time.Second)]++
		}
		for second, n := range perSecond {
			must.Less(t, 100, n, must.Sprintf("in second %d", second)) // about 23
		}
	})

	// A refusal ends the session only if another one comes before a yes.
	noAnswer := errors.New("no server")
	for _, tc := range []struct {
		name    string
		answers []error
		checks  int64 // until the end, 0 if the session goes on
	}{
		{"refused", []error{nil, nil, refusal}, 4},
		{"refused once", []error{nil, refusal, nil}, 0},
		{"refused once now and then", []error{refusal, nil, refusal, nil}, 0},
		{"refused once after no answer", []error{noAnswer, noAnswer, refusal, nil}, 0},
		{"refused after no answer", []error{noAnswer, noAnswer, refusal}, 4},
		{"no answer takes no refusal back", []error{refusal, noAnswer, noAnswer, refusal, nil}, 4},
		{"no answer", []error{noAnswer}, 0},
		{"expired", []error{nil, errLoginExpired}, 2},
	} {
		run(tc.name, func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
			answers := &loginAnswers{answers: tc.answers}
			w.check = answers.check
			go w.run(ctx)
			time.Sleep(time.Hour)
			if tc.checks == 0 {
				must.Eq(t, 0, len(ended))
				must.Greater(t, 60, answers.asked.Load())
				return
			}
			must.Eq(t, 1, len(ended))
			must.ErrorIs(t, <-ended, tc.answers[min(int(tc.checks), len(tc.answers))-1])
			must.Eq(t, tc.checks, answers.asked.Load())
		})
	}
	run("a refusal is confirmed soon", func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
		checks := make(chan time.Time, 10)
		w.check = func() error { checks <- time.Now(); return refusal }
		go w.run(ctx)
		<-ended
		first := <-checks
		must.Eq(t, times.again, (<-checks).Sub(first))
	})

	// The first check has its answer only after the refusal of the second one, and before the third one.
	for _, tc := range []struct {
		name         string
		first, third error
		sessionEnds  bool
	}{
		{"an old yes takes no refusal back", nil, refusal, true},
		{"an old refusal does not confirm a new one", refusal, nil, false},
	} {
		run(tc.name, func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
			var asked atomic.Int64
			release := make(chan struct{})
			w.check = func() error {
				switch asked.Add(1) {
				case 1:
					<-release
					return tc.first
				case 2:
					time.AfterFunc(times.again/2, func() { close(release) })
					return refusal
				case 3:
					return tc.third
				}
				return nil
			}
			go w.run(ctx)
			time.Sleep(time.Hour)
			must.Eq(t, tc.sessionEnds, len(ended) == 1)
			must.Eq(t, tc.sessionEnds, asked.Load() == 3)
		})
	}

	run("a check that began before the refusal does not confirm it", func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
		var asked atomic.Int64
		second := make(chan struct{})
		w.check = func() error {
			switch asked.Add(1) {
			case 1:
				<-second
				return refusal
			case 2:
				close(second)
				time.Sleep(times.again / 2)
				return refusal
			}
			return nil
		}
		go w.run(ctx)
		time.Sleep(time.Hour)
		must.Eq(t, 0, len(ended))
		must.Greater(t, 60, asked.Load())
	})

	// The token is deleted at another time for each session. A check sees what was so at its begin.
	for _, tc := range []struct{ answer, most time.Duration }{
		{time.Second, time.Minute}, {9 * time.Second, time.Minute}, {11 * time.Second, time.Minute}, {maxLoginAnswer, time.Minute},
		{40 * time.Second, times.interval + times.again + 80*time.Second},
		{time.Minute, 4 * time.Minute},
	} {
		run(fmt.Sprintf("each answer takes %v", tc.answer), func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
			const sessions = 200
			lives := make(chan time.Duration, sessions)
			for i := range sessions {
				deleted := time.Now().Add(5*time.Minute + time.Duration(i)*time.Second)
				w := *w
				w.check = func() error {
					gone := !time.Now().Before(deleted)
					time.Sleep(tc.answer)
					if gone {
						return refusal
					}
					return nil
				}
				w.end = func(error) { lives <- time.Since(deleted) }
				go w.run(ctx)
			}
			go w.run(ctx) // its token is good
			time.Sleep(time.Hour)
			must.Eq(t, sessions, len(lives))
			for range sessions {
				must.Between(t, 0, <-lives, tc.most)
			}
			must.Eq(t, 0, len(ended))
		})
	}

	run("calls that hang for ever", func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
		var log bytes.Buffer
		w.logger = hclog.New(&hclog.LoggerOptions{Level: hclog.Warn, Output: &log})
		hung := make(chan error)
		answerAll := sync.OnceFunc(func() { close(hung) })
		defer answerAll()
		var asked atomic.Int64
		var well, deleted atomic.Bool
		w.check = func() error {
			asked.Add(1)
			switch {
			case !well.Load():
				return <-hung
			case deleted.Load():
				return refusal
			}
			return nil
		}
		go w.run(ctx)
		time.Sleep(100 * time.Second)
		must.Eq(t, maxOpenLoginChecks, asked.Load())
		time.Sleep(10 * loginCheckStuck)
		must.Between(t, maxOpenLoginChecks+8, asked.Load(), maxOpenLoginChecks+10)
		must.Eq(t, 1, strings.Count(log.String(), "\n"), must.Sprint(log.String()))

		// The servers are well again: after one answer all is as before, although the old calls still hang
		well.Store(true)
		time.Sleep(2 * loginCheckStuck)
		before := asked.Load()
		time.Sleep(time.Hour)
		must.Greater(t, before+60, asked.Load())
		must.Eq(t, 0, len(ended))

		answerAll() // the old answers come late
		time.Sleep(time.Second)
		deleted.Store(true)
		start := time.Now()
		must.ErrorIs(t, <-ended, refusal)
		must.LessEq(t, time.Minute, time.Since(start))
	})

	run("expiry while no server answers", func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
		start := time.Now()
		expiresIn(w, time.Hour)
		stuck := make(chan error)
		defer close(stuck)
		w.check = func() error { return <-stuck }
		go w.run(ctx)
		must.ErrorIs(t, <-ended, errLoginExpired)
		must.Eq(t, time.Hour+loginExpiryLeeway, time.Since(start))
	})
	run("nothing is checked after the expiry", func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
		expiresIn(w, time.Hour)
		answers := &loginAnswers{answers: []error{nil}}
		w.check = answers.check
		go w.run(ctx)
		must.ErrorIs(t, <-ended, errLoginExpired)
		before := answers.asked.Load()
		time.Sleep(time.Hour)
		must.Eq(t, before, answers.asked.Load())
		must.Eq(t, 0, len(ended))
	})
	for name, set := range map[string]time.Duration{"the clock is set forward": never, "the clock is set back": -time.Hour} {
		run(name, func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
			expiresIn(w, 2*time.Hour)
			answers := &loginAnswers{answers: []error{nil}}
			w.check = answers.check
			var moved atomic.Int64 // by the clock of the wall, no timer sees it
			w.now = func() time.Time { return time.Now().Add(time.Duration(moved.Load())) }
			go w.run(ctx)
			time.Sleep(time.Hour)
			must.Eq(t, 0, len(ended))
			moved.Store(int64(set))
			start, before := time.Now(), answers.asked.Load()
			must.ErrorIs(t, <-ended, errLoginExpired)
			if set > 0 {
				must.LessEq(t, times.interval, time.Since(start))
				synctest.Wait()
				must.Eq(t, before, answers.asked.Load())
			} else {
				must.Eq(t, 2*time.Hour+loginExpiryLeeway, time.Since(start))
			}
		})
	}

	run("an answer that comes after the session", func(t *testing.T, _ context.Context, w *loginWatch, ended chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		answer := make(chan error)
		w.check = func() error { <-answer; return errLoginExpired }
		go w.run(ctx)
		time.Sleep(time.Minute)
		cancel()
		close(answer)
		synctest.Wait()
		must.Eq(t, 0, len(ended))
	})
	run("an answer that comes with the end of the session", func(t *testing.T, _ context.Context, w *loginWatch, ended chan error) {
		for range 100 { // which one is seen first is by chance
			ctx, cancel := context.WithCancel(t.Context())
			w := *w
			expiresIn(&w, time.Hour)
			var asked atomic.Bool
			w.check = func() error { asked.Store(true); return errLoginExpired }
			w.now = func() time.Time {
				if asked.Load() {
					cancel() // the answer waits already
				}
				time.Sleep(time.Millisecond)
				return time.Now()
			}
			go w.run(ctx)
		}
		time.Sleep(2 * time.Hour)
		must.Eq(t, 0, len(ended))
	})
	run("the expiry comes with the end of the session", func(t *testing.T, _ context.Context, w *loginWatch, ended chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		expiresIn(w, time.Hour)
		w.now = func() time.Time {
			now := time.Now()
			if !now.Before(w.expires.Add(loginExpiryLeeway)) {
				cancel()
			}
			return now
		}
		w.run(ctx)
		must.Eq(t, 0, len(ended))
	})
	run("no expiry after the session", func(t *testing.T, _ context.Context, w *loginWatch, ended chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		expiresIn(w, time.Hour)
		go w.run(ctx)
		time.Sleep(time.Minute)
		cancel()
		time.Sleep(2 * time.Hour)
		must.Eq(t, 0, len(ended))
	})
	run("without ACLs", func(t *testing.T, ctx context.Context, w *loginWatch, ended chan error) {
		a := &Allocations{loginTimes: times} // a check would need its client
		a.watchLogin(ctx, execLogin, nil, "", "", nil, w.end)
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

// The user gets the reason, not the exit code of the command that was ended because of it.
func TestEndExec_ReasonBeforeExitCode(t *testing.T) {
	ci.Parallel(t)
	user, conn := net.Pipe()
	defer user.Close()
	stream := newExecStream(nil, codec.NewEncoder(conn, structs.MsgpackHandle), func() {})
	exit := make(chan error, 1)
	go endExec(conn, stream, func(error) { exit <- stream.Send(drivers.NewExecStreamingResponseExit(137)) }, errLoginExpired, 10*time.Second)
	var got cstructs.StreamErrWrapper
	must.NoError(t, codec.NewDecoder(user, structs.MsgpackHandle).Decode(&got))
	must.NotNil(t, got.Error)
	must.StrContains(t, got.Error.Message, errLoginExpired.Error())
	must.ErrorIs(t, <-exit, errExecEnded)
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
		record, id   string // what the log has of an end, and the key for the session
	}{
		{"Allocations.Exec", []string{acl.NamespaceCapabilityAllocExec, acl.NamespaceCapabilityAllocNodeExec}, drivers.FSIsolationNone,
			func(b *consoleBench, token string) any {
				return &cstructs.AllocExecRequest{AllocID: b.alloc.ID, Task: b.task, Cmd: []string{"cat"},
					QueryOptions: b.request(token).QueryOptions}
			}, "the session has ended: ", "task exec session ended with an error", "exec_id"},
		{"Allocations.Console", []string{acl.NamespaceCapabilityVMConsole}, "",
			func(b *consoleBench, token string) any { return b.request(token) }, "", `"phase":"end"`, "console_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newConsoleBenchWith(t, &consoleDriver{isolation: tc.isolation}, cacheForAnHour)
			servers := &loginServers{RPCHandler: b.server}
			b.client.UpdateConfig(func(c *config.Config) { c.RPCHandler = servers })
			b.client.endpoints.Allocations.loginTimes = loginTimes{
				interval: 100 * time.Millisecond, again: 50 * time.Millisecond}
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
			// A token is refused already 2 seconds before it expires, so this one can be used for 2
			expires := time.Now().Add(4 * time.Second)
			token.ExpirationTime = &expires
			must.NoError(t, store.UpsertACLTokens(structs.MsgTypeTestSetup, next(), []*structs.ACLToken{token}))
			user = open(token.SecretID)
			servers.off.Store(true) // the client knows the expiry itself
			mustEnd(user, "the ACL token has expired")
			servers.off.Store(false)

			// A workload has its rights through its job, and as long as its allocation runs.
			job := mock.BatchJob()
			job.TaskGroups[0].Count = 1
			job.TaskGroups[0].Tasks[0].Config = map[string]any{"run_for": "10m"}
			setPolicy("workload", &structs.JobACL{Namespace: job.Namespace, JobID: job.ID}, tc.capabilities...)
			allocs := testutil.WaitForRunningWithToken(t, b.server.RPC, job, b.root.SecretID)
			must.Len(t, 1, allocs)
			workload, err := store.AllocByID(nil, allocs[0].ID)
			must.NoError(t, err)
			user = open(workload.SignedIdentities[job.TaskGroups[0].Tasks[0].Name])
			must.NoError(t, b.server.RPC("Job.Deregister", &structs.JobDeregisterRequest{JobID: job.ID,
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: b.root.SecretID},
			}, &structs.JobDeregisterResponse{}))
			mustEnd(user, "the ACL token has expired")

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

			ends := map[any]bool{}
			for line := range strings.Lines(b.log.String()) {
				if strings.Contains(line, tc.record) && strings.Contains(line, tc.prefix+"the ACL token ") {
					var fields map[string]any
					must.NoError(t, json.Unmarshal([]byte(line), &fields))
					must.NotNil(t, fields[tc.id], must.Sprint(line))
					ends[fields[tc.id]] = true
				}
			}
			must.MapLen(t, 6+len(tc.capabilities), ends)
		})
	}
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// loginExpiryLeeway is how long a session goes on after the expiry of its token, in case the
	// clocks of the node and of the servers differ.
	loginExpiryLeeway = 2 * time.Second

	// maxOpenLoginChecks is how many checks of one session can be open. More than one is open only
	// while a server is alive and stuck.
	maxOpenLoginChecks = 3
)

// loginTimes are the times of the checks of the login of an open session.
type loginTimes struct {
	interval time.Duration // the longest time from a check to the next one
	answer   time.Duration // how long a check waits for its answer
	again    time.Duration // from a refusal to the check that confirms it
}

// defaultLoginTimes end a session within a minute after the token of its user is gone.
var defaultLoginTimes = loginTimes{interval: 35 * time.Second, answer: 10 * time.Second, again: 5 * time.Second}

// errLoginNoAnswer is no reason to end a session.
var errLoginNoAnswer = errors.New("no answer in time")

// loginEnd is the reason why a session ends that was in order when it began.
type loginEnd struct{ reason string }

func (e *loginEnd) Error() string { return e.reason }

var (
	errLoginExpired   = &loginEnd{"the ACL token has expired"}
	errLoginTokenGone = &loginEnd{"the ACL token was deleted or is no longer valid"}
)

// taskLogin is a kind of session at a task that gives its user what the task has.
type taskLogin struct {
	capability string // the right for it, in the namespace of the allocation
	method     string // asks the servers about the policies bound to the job
	name       string // what an error calls it
}

var (
	execLogin    = taskLogin{acl.NamespaceCapabilityAllocExec, "Alloc.CheckExecBoundPolicies", "exec"}
	consoleLogin = taskLogin{acl.NamespaceCapabilityVMConsole, "Alloc.CheckConsoleBoundPolicies", "the console"}
)

// checkRight checks the right for the login. checkTaskLogin has the rest.
func (l taskLogin) checkRight(aclObj *acl.ACL, namespace string) error {
	if aclObj != nil && !aclObj.AllowNsOp(namespace, l.capability) {
		return structs.ErrPermissionDenied
	}
	return nil
}

// watchLogin checks from time to time, until ctx is done, whether the user of an open session
// could still start it, and calls end with the reason when that is no longer so. who is the user,
// nil if ACLs are off: there is nothing to check then.
func (a *Allocations) watchLogin(ctx context.Context, login taskLogin, ar interfaces.AllocRunner, task, token string,
	who *structs.AuthenticatedIdentity, end func(why error)) {

	if who == nil {
		return
	}
	watch := &loginWatch{
		loginTimes: a.loginTimes,
		now:        time.Now,
		check:      func() error { return a.checkLogin(login, ar, task, token) },
		end:        end,
		logger:     a.c.logger.With("alloc_id", ar.Alloc().ID, "task", task),
	}
	if who.ACLToken.HasExpirationTime() {
		watch.expires = who.ACLToken.ExpirationTime
	}
	go watch.run(ctx)
}

// loginWatch watches the login of one session.
type loginWatch struct {
	loginTimes
	expires *time.Time // nil if never
	now     func() time.Time
	check   func() error // a *loginEnd if the login is refused, another error if there is no answer
	end     func(why error)
	logger  hclog.Logger
}

// run calls end once, or not at all if ctx is done first. The expiry needs no answer.
func (w *loginWatch) run(ctx context.Context) {
	open := make(chan struct{}, maxOpenLoginChecks)
	refused := false
	for {
		// The time is another one for each session, so that many do not ask the servers at once
		wait := w.interval/2 + helper.RandomStagger(w.interval/2)
		if refused {
			wait = w.again
		}
		err := w.await(ctx, wait, nil)
		if errors.Is(err, errLoginNoAnswer) {
			err = w.ask(ctx, open)
		}
		if ctx.Err() != nil {
			return
		}
		// A server that has just started can refuse a good token, so a refusal needs a second one
		// right after it. Only the expiry of a token is final.
		var why *loginEnd
		isRefusal := errors.As(err, &why)
		if isRefusal && (refused || why == errLoginExpired) {
			w.end(why)
			return
		}
		if err != nil && !isRefusal {
			w.logger.Debug("the login of an open session could not be checked, the session goes on", "error", err)
		}
		refused = isRefusal
	}
}

// ask makes one check. A call to a server cannot be taken back: one without an answer stays open,
// and its answer does not count any more.
func (w *loginWatch) ask(ctx context.Context, open chan struct{}) error {
	select {
	case open <- struct{}{}:
	default:
		return errLoginNoAnswer
	}
	answer := make(chan error, 1)
	go func() {
		defer func() { <-open }()
		answer <- w.check()
	}()
	return w.await(ctx, w.answer, answer)
}

// await returns the answer, errLoginNoAnswer if there is none after the time, or errLoginExpired
// once the token has expired.
func (w *loginWatch) await(ctx context.Context, most time.Duration, answer <-chan error) error {
	timeout := time.After(most)
	late := false
	for {
		var expiry <-chan time.Time
		if w.expires != nil {
			// The clock of the wall counts (Round takes the other one away): it can be set, and a
			// timer can stand still while the machine sleeps.
			left := w.expires.Add(loginExpiryLeeway).Round(0).Sub(w.now())
			if left <= 0 {
				return errLoginExpired
			}
			expiry = time.After(left)
		}
		if late {
			return errLoginNoAnswer
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-answer:
			return err
		case <-timeout:
			late = true
		case <-expiry:
		}
	}
}

// checkLogin checks with the servers what the start of the session has checked, and returns a
// *loginEnd if the login is refused now. Only that ends a session: when the servers do not answer,
// or have an error of their own, an operator may need it the most.
func (a *Allocations) checkLogin(login taskLogin, ar interfaces.AllocRunner, task, token string) error {
	aclObj, _, err := a.c.resolveTokenAndACL(token, askServers)
	switch structs.RefusalOf(err) {
	case nil:
	case structs.ErrTokenExpired:
		return errLoginExpired
	default:
		return errLoginTokenGone
	}
	if err == nil {
		err = login.checkRight(aclObj, ar.Alloc().Namespace)
	}
	if err == nil {
		_, err = a.checkTaskLogin(login, ar, aclObj, task, token)
	}
	if structs.IsErrPermissionDenied(err) || structs.RefusalOf(err) != nil {
		return &loginEnd{fmt.Sprintf("the ACL token has no right to the session any more: %v", err)}
	}
	return err
}

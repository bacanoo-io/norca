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

	// maxOpenLoginChecks is how many checks of one session can wait for an answer. More begin only
	// each loginCheckStuck then, as a call to a server that hangs cannot be taken back.
	maxOpenLoginChecks = 3
	loginCheckStuck    = 10 * time.Minute
)

// loginTimes are the times of the checks of the login of an open session.
type loginTimes struct {
	interval time.Duration // the longest time from the begin of a check to the begin of the next one
	again    time.Duration // from a refusal to the check that confirms it
}

// defaultLoginTimes end a session within a minute after the token of its user is gone, if the
// servers take 12 seconds at most for each check.
var defaultLoginTimes = loginTimes{interval: 30 * time.Second, again: 5 * time.Second}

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
//
// A server that has just started can refuse a good token, so a refusal ends the session only when
// a check that began after it is refused too. Only a yes of such a check takes it back. An answer
// counts whenever it comes: servers that are always slow must not keep a session open.
func (w *loginWatch) run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type loginAnswer struct {
		check int
		err   error
	}
	answers := make(chan loginAnswer)
	var (
		began     int       // number of the newest check
		beganAt   time.Time // when it began
		answered  int       // number of the newest check with an answer, older ones are given up
		confirmBy int       // number of the first check that can confirm a refusal, 0 without one
		warned    bool
	)
	next := time.NewTimer(w.pause())
	defer next.Stop()
	for !w.expired() {
		var expiry <-chan time.Time
		if w.expires != nil {
			expiry = time.After(w.untilExpiry())
		}
		select {
		case <-ctx.Done():
			return
		case <-expiry:
		case <-next.C:
			next.Reset(w.pause())
			switch {
			case w.expired(): // nothing to check any more
			case began-answered < maxOpenLoginChecks || time.Since(beganAt) >= loginCheckStuck:
				began++
				beganAt = time.Now()
				go func(check int) {
					err := w.check()
					select {
					case answers <- loginAnswer{check, err}:
					case <-ctx.Done():
					}
				}(began)
			case !warned:
				warned = true
				w.logger.Warn("the servers do not answer whether the login of an open session is still good, the session goes on")
			}
		case answer := <-answers: // none comes after the end of ctx
			answered = max(answered, answer.check)
			confirms := confirmBy > 0 && answer.check >= confirmBy
			var why *loginEnd
			switch {
			case errors.As(answer.err, &why):
				// Neither an expiry nor the end of an allocation is ever taken back
				if confirms || why == errLoginExpired {
					w.end(why)
					return
				}
				if confirmBy == 0 {
					confirmBy = began + 1
					next.Reset(w.again)
				}
			case answer.err != nil:
				w.logger.Debug("the login of an open session could not be checked, the session goes on", "error", answer.err)
			case confirms:
				confirmBy = 0
			}
		}
	}
	if ctx.Err() == nil {
		w.end(errLoginExpired)
	}
}

// pause is another time for each session, so that many do not ask the servers at once.
func (w *loginWatch) pause() time.Duration {
	return w.interval/2 + helper.RandomStagger(w.interval/2)
}

// untilExpiry follows the clock of the wall (Round takes the other one away): it can be set, and a
// timer can stand still while the machine sleeps.
func (w *loginWatch) untilExpiry() time.Duration {
	return w.expires.Add(loginExpiryLeeway).Round(0).Sub(w.now())
}

func (w *loginWatch) expired() bool {
	return w.expires != nil && w.untilExpiry() <= 0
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

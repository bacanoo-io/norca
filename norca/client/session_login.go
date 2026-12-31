// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// maxLoginCheckInterval is the longest time between two checks of the login of an open
	// session. With the time that an answer may take, a session ends within a minute after the
	// token of its user is gone.
	maxLoginCheckInterval = 40 * time.Second

	// loginExpiryLeeway is how long a session goes on after the expiry of its token, in case the
	// clocks of the node and of the servers differ.
	loginExpiryLeeway = 2 * time.Second
)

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
	var expires *time.Time
	if who.ACLToken.HasExpirationTime() {
		expires = who.ACLToken.ExpirationTime
	}
	go watchLogin(ctx, a.loginCheckInterval, expires, func() error { return a.loginLost(login, ar, task, token) }, end)
}

// watchLogin calls end once, or not at all if ctx is done first. The expiry needs no server, and
// does not wait for a check that has no answer yet.
func watchLogin(ctx context.Context, interval time.Duration, expires *time.Time, lost func() error, end func(why error)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var once sync.Once
	endOnce := func(why error) {
		once.Do(func() {
			if ctx.Err() == nil {
				end(why)
			}
		})
		cancel()
	}
	if expires != nil {
		timer := time.AfterFunc(time.Until(expires.Add(loginExpiryLeeway)), func() { endOnce(errLoginExpired) })
		defer timer.Stop()
	}
	for {
		// The time is another one for each session, so that many do not ask the servers at once
		timer := time.NewTimer(interval/2 + helper.RandomStagger(interval/2))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if why := lost(); why != nil {
			endOnce(why)
			return
		}
	}
}

// loginLost checks with the servers what the start of the session has checked, and returns the
// reason if the login is refused now. Only that ends a session: when the servers do not answer,
// or have an error of their own, an operator may need it the most.
func (a *Allocations) loginLost(login taskLogin, ar interfaces.AllocRunner, task, token string) error {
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
	if err != nil {
		a.c.logger.Debug("the login of an open session could not be checked, the session goes on",
			"alloc_id", ar.Alloc().ID, "task", task, "error", err)
	}
	return nil
}

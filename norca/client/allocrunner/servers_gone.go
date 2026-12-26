// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"errors"
	"reflect"
	"sync"

	"github.com/bacanoo-io/norca/norca/client/config"
)

var errServersGone = errors.New("the allocation is stopped because the client is disconnected")

// serversGone is the way of an allocation to all that is not on its node. Once the allocation is
// stopped because the client is disconnected, nobody waits there: a request of a hook, of a task
// that starts or of one that stops ends at once for its caller, and goes on alone. The servers
// count the time that the job gives the tasks to stop, and nothing else, before they start the next
// allocation.
//
// It does not know which hooks there are. All the requests of the runner and of its task runners go
// through it, and the kill of the next task does not wait for the cleanup of the one before.
type serversGone struct {
	once sync.Once
	gone chan struct{}

	// ended is closed when no task runs any more. What comes then has all the time.
	ended chan struct{}
}

func newServersGone() *serversGone {
	return &serversGone{gone: make(chan struct{}), ended: make(chan struct{})}
}

func (s *serversGone) stopWaiting() { s.once.Do(func() { close(s.gone) }) }

// call runs fn and returns its error, or errServersGone as soon as nobody is to wait for it.
func (s *serversGone) call(fn func() error) error {
	select {
	case <-s.ended:
		return fn()
	default:
	}
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-s.gone:
		return errServersGone
	}
}

// serversGoneRPC sends the requests of an allocation to the servers.
type serversGoneRPC struct {
	config.RPCer
	gone *serversGone
}

// RPC gives the request its own copies: the caller may go on before it has ended.
func (r *serversGoneRPC) RPC(method string, args, reply any) error {
	ownArgs, ownReply := shallowCopy(args), shallowCopy(reply)
	err := r.gone.call(func() error { return r.RPCer.RPC(method, ownArgs, ownReply) })
	if !errors.Is(err, errServersGone) {
		if to := reflect.ValueOf(reply); to.Kind() == reflect.Pointer && !to.IsNil() {
			to.Elem().Set(reflect.ValueOf(ownReply).Elem())
		}
	}
	return err
}

// shallowCopy returns a pointer to a copy of what v points to, and any other v as it is.
func shallowCopy(v any) any {
	from := reflect.ValueOf(v)
	if from.Kind() != reflect.Pointer || from.IsNil() {
		return v
	}
	to := reflect.New(from.Type().Elem())
	to.Elem().Set(from.Elem())
	return to.Interface()
}

// DestroyDisconnected destroys the runner as Destroy does, and does not wait for the servers, nor
// for Consul or Vault, until the tasks have ended. A stop that waits for them already goes on.
func (ar *allocRunner) DestroyDisconnected() {
	ar.serversGone.stopWaiting()
	ar.Destroy()
}

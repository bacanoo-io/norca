// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"net/http"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// serverError marks an error of a check of a job that is not a fault of the
// job: one of the state, or of a service that the check asks.
type serverError struct{ err error }

func (e *serverError) Error() string { return e.err.Error() }
func (e *serverError) Unwrap() error { return e.err }

// asServerError marks err, if there is one, as an error of the server.
func asServerError(err error) error {
	if err == nil {
		return nil
	}
	return &serverError{err}
}

// refused returns the error of a check of a request as the endpoint answers it:
// with the status 400, because the same request is refused again. An error with
// a status of its own keeps it. An error of the server, also when it is one of
// many, gets none: the request may be fine.
func refused(err error) error {
	if err == nil || structs.IsErrRPCCoded(err) {
		return err
	}
	if _, ok := errors.AsType[*serverError](err); ok {
		return err
	}
	return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
}

// withoutStatus returns an error of an RPC without the status in its text, for
// a text that people read.
func withoutStatus(err error) error {
	if _, msg, ok := structs.CodeFromRPCCodedErr(err); ok {
		return errors.New(msg)
	}
	return err
}

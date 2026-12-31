// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"context"
	"io"
	"strconv"
	"strings"
)

// Console connects stdin and stdout with the serial console of the VM of a
// task. The output begins with the last output from before.
//
// One client at a time has the console. If another client has it, Console
// returns an error, or ends the session of that client if takeOver is set.
//
// Console returns when the session ends, and always with an error: that of ctx
// if ctx is done, else one whose text says why it ended, for example that the
// VM has ended. The end of stdin does not end the session. A session ends when
// more than 1 MiB of input waits for the VM, so do not send a large file.
//
// As with Exec, a read of stdin that waits goes on after Console has returned.
func (a *Allocations) Console(ctx context.Context, alloc *Allocation, task string, takeOver bool,
	stdin io.Reader, stdout io.Writer, q *QueryOptions) error {

	if stdin == nil {
		stdin = strings.NewReader("")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	s := &execSession{
		client: a.client,
		alloc:  alloc,
		action: "console",
		params: map[string]string{"task": task, "take_over": strconv.FormatBool(takeOver)},
		stdin:  stdin,
		stdout: stdout,
		stderr: io.Discard,
		q:      q,
	}
	_, err := s.run(ctx)
	return err
}

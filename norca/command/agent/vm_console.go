// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
)

// consoleEndLimit is how long the rest of a session may take after its end. A
// user whose terminal takes nothing must not keep the connection.
const consoleEndLimit = 5 * time.Second

// allocConsole connects a websocket with the console of a VM. Its messages are
// those of an exec session.
func (s *HTTPServer) allocConsole(allocID string, resp http.ResponseWriter, req *http.Request) (any, error) {
	args := cstructs.AllocConsoleRequest{AllocID: allocID, Task: req.URL.Query().Get("task")}
	if value := req.URL.Query().Get("take_over"); value != "" {
		var err error
		if args.TakeOver, err = strconv.ParseBool(value); err != nil {
			return nil, CodedError(http.StatusBadRequest, fmt.Sprintf("take_over value is not a boolean: %v", err))
		}
	}
	if s.parse(resp, req, &args.QueryOptions.Region, &args.QueryOptions) {
		return nil, nil
	}

	conn, err := s.upgradeExec(resp, req, &args.QueryOptions)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return s.execStreamImpl(conn, "Allocations.Console", allocID, &args, consoleEndLimit)
}

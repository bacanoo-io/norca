// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An identifier may have a "/", which a client sends as "%2F". req.URL.Path is
// unescaped, and there the "/" of an identifier looks like one between two
// segments: the release "web/rollback" is the rollback of the release "web". So
// a handler whose path goes on after an identifier, or that has a word at its
// place, cuts the path as it was sent, and unescapes the parts then.

// escapedPath returns what follows prefix in the path of the request, still
// escaped. It is empty when the path has the prefix only unescaped, as
// "/v1/node/pool%2Fx" has "/v1/node/pool/": the router matches the unescaped
// path.
func escapedPath(req *http.Request, prefix string) string {
	path := req.URL.EscapedPath()
	rest := path
	for range strings.Count(prefix, "/") {
		_, after, ok := strings.Cut(rest, "/")
		if !ok {
			return ""
		}
		rest = after
	}
	if unescapePath(strings.TrimSuffix(path, rest)) != prefix {
		return ""
	}
	return rest
}

// pathParts returns the unescaped segments of the path after prefix; one empty
// segment when there is nothing.
func pathParts(req *http.Request, prefix string) []string {
	parts := strings.Split(escapedPath(req, prefix), "/")
	for i, part := range parts {
		parts[i] = unescapePath(part)
	}
	return parts
}

// unescapePath unescapes a piece of an escapedPath.
func unescapePath(s string) string {
	if out, err := url.PathUnescape(s); err == nil {
		return out
	}
	return s // EscapedPath returns no invalid escape
}

// splitJobPath returns the job and the action (structs.JobPathActions, "" for
// none) of an escapedPath after "/v1/job/". A client that sends the "/" of a
// job ID as it is works too: the action is at the end.
func splitJobPath(path string) (jobID, action string) {
	action = structs.JobPathAction(path)
	if action == "" {
		return unescapePath(path), ""
	}
	return unescapePath(strings.TrimSuffix(path, "/"+action)), action
}

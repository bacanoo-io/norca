// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// The message that takes the place of a refused event is short whatever of the
// event was too long, and those of two events stay apart.
func TestOmittedMessage(t *testing.T) {
	ci.Parallel(t)
	long := strings.Repeat("\u00e9", 100<<10)
	event := func(key string) *Event {
		return &Event{Index: 7, Topic: "Job", Type: "JobRegistered", Namespace: "dev", Key: key, Job: key,
			JSON: []byte(`{"Payload":"` + long + `"}`)}
	}
	a := OmittedMessage("norca", "global", event(long+"a"), OmittedTooLarge)
	b := OmittedMessage("norca", "global", event(long+"b"), OmittedTooLarge)
	must.Less(t, 10<<10, a.Size())
	must.NotEq(t, a.Header.Get(HeaderMsgID), b.Header.Get(HeaderMsgID))
	must.Eq(t, "norca.global.dev.Job", a.Subject)

	// An event with a key of a usual length keeps its deduplication ID.
	short := event("web")
	must.Eq(t, EventMsgID("global", short), OmittedMessage("norca", "global", short, OmittedRefused).Header.Get(HeaderMsgID))
}

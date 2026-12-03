// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// The settings of an autopilot configuration of a release are encoded with
// their durations in nanoseconds, as the servers encode them, and decoded
// from nanoseconds or texts.
func TestReleaseAutopilotSettings_JSON(t *testing.T) {
	settings := &ReleaseAutopilotSettings{
		LastContactThreshold: 200 * time.Millisecond, StandbyFailoverAfter: time.Minute, TargetVoters: 3,
	}
	data, err := json.Marshal(settings)
	must.NoError(t, err)
	must.StrContains(t, string(data), `"LastContactThreshold":200000000`)

	var back ReleaseAutopilotSettings
	must.NoError(t, json.Unmarshal(data, &back))
	must.Eq(t, *settings, back)

	var text ReleaseAutopilotSettings
	must.NoError(t, json.Unmarshal([]byte(`{"ServerStabilizationTime": "10s", "StandbyCooldown": null, "MinQuorum": 3}`), &text))
	must.Eq(t, ReleaseAutopilotSettings{ServerStabilizationTime: 10 * time.Second, MinQuorum: 3}, text)

	err = json.Unmarshal([]byte(`{"LastContactThreshold": "fast"}`), &text)
	must.ErrorContains(t, err, "LastContactThreshold")
	err = json.Unmarshal([]byte(`{"LastContactThreshold": true}`), &text)
	must.ErrorContains(t, err, "LastContactThreshold")
}

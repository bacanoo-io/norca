// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package consulcompat_test

import (
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A bad token is refused as Consul refuses one, whatever is wrong with it.
func TestConsulCompat_BadToken(t *testing.T) {
	ci.Parallel(t)
	// The client itself looks at the token for this store of the KV, the
	// servers do for the services.
	c := kvBackends["nats"].cluster(t, true)

	expired := mock.ACLManagementToken()
	expired.ExpirationTime = pointer.Of(time.Now().Add(-time.Minute))
	must.NoError(t, c.server.State().UpsertACLTokens(structs.MsgTypeTestSetup, 2000, []*structs.ACLToken{expired}))

	for name, secret := range map[string]string{
		"text":    "nonsense",
		"unknown": uuid.Generate(),
		"expired": expired.SecretID,
	} {
		for _, path := range []string{"/v1/catalog/services", "/v1/kv/key"} {
			t.Run(name+path, func(t *testing.T) {
				resp, err := http.Get(fmt.Sprintf("http://%s%s?token=%s", c.addr, path, secret))
				must.NoError(t, err)
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				must.NoError(t, err)
				must.Eq(t, http.StatusForbidden, resp.StatusCode, must.Sprintf("answer: %s", body))
			})
		}
	}
}

// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/shoenig/test/must"
)

func TestConfig_ParseServerMTLS(t *testing.T) {
	ci.Parallel(t)

	c, err := parseTestConfig(t, `
server {
  mtls {
    trust_domain        = "prod.example"
    leaf_cert_ttl       = "12h"
    ca_cert_ttl         = "87600h"
    ca_activation_delay = "48h"
  }
}
`)
	must.NoError(t, err)
	merged := DefaultConfig().Merge(c)
	conf := merged.Server.MTLS.Copy()
	must.NoError(t, conf.Finalize())
	must.Eq(t, "prod.example", conf.TrustDomain)
	must.Eq(t, 12*time.Hour, conf.LeafCertTTL)
	must.Eq(t, 87600*time.Hour, conf.CACertTTL)
	must.Eq(t, 48*time.Hour, conf.ActivationDelay())
	must.True(t, conf.IsEnabled())

	merged = DevConfig(nil).Merge(c)
	must.NoError(t, merged.normalizeAddrs())
	serverConf, err := convertServerConfig(merged)
	must.NoError(t, err)
	must.Eq(t, 12*time.Hour, serverConf.MTLSConfig.LeafCertTTL)
	must.Eq(t, 48*time.Hour, serverConf.MTLSConfig.ActivationDelay())

	// "0s" (one-step rotation) survives the merge with the defaults, with
	// an mtls block whose delay is set (a finalized one too) and the
	// conversion to the server configuration.
	zero, err := parseTestConfig(t, `
server {
  mtls {
    ca_activation_delay = "0s"
  }
}
`)
	must.NoError(t, err)
	conf = DefaultConfig().Merge(zero).Server.MTLS.Copy()
	must.NoError(t, conf.Finalize())
	must.Eq(t, 0, conf.ActivationDelay())
	conf = DefaultConfig().Merge(c).Merge(zero).Server.MTLS.Copy()
	must.NoError(t, conf.Finalize())
	must.Eq(t, 0, conf.ActivationDelay())
	conf = config.DefaultMTLSConfig().Merge(zero.Server.MTLS)
	must.NoError(t, conf.Finalize())
	must.Eq(t, 0, conf.ActivationDelay())
	merged = DevConfig(nil).Merge(zero)
	must.NoError(t, merged.normalizeAddrs())
	serverConf, err = convertServerConfig(merged)
	must.NoError(t, err)
	must.Eq(t, 0, serverConf.MTLSConfig.ActivationDelay())

	negative, err := parseTestConfig(t, `
server {
  mtls {
    ca_activation_delay = "-1h"
  }
}
`)
	must.NoError(t, err)
	merged = DevConfig(nil).Merge(negative)
	must.NoError(t, merged.normalizeAddrs())
	_, err = convertServerConfig(merged)
	must.ErrorContains(t, err, "ca_activation_delay must not be negative")

	_, err = parseTestConfig(t, `
server {
  mtls {
    leaf_ttl = "12h"
  }
}
`)
	must.ErrorContains(t, err, "leaf_ttl")

	// a region trusts only its own CA: the federation key is refused as
	// any other unknown key of the mtls block is
	mtlsKey := func(key string) error {
		_, err := parseTestConfig(t, "server {\n  mtls {\n    "+key+" = true\n  }\n}\n")
		return err
	}
	unknown := mtlsKey("not_a_key")
	must.ErrorContains(t, unknown, "not_a_key")
	federation := mtlsKey("federation")
	must.Error(t, federation)
	must.Eq(t, strings.ReplaceAll(unknown.Error(), "not_a_key", "federation"), federation.Error())

	bad, err := parseTestConfig(t, `
server {
  mtls {
    trust_domain = "Not Valid"
  }
}
`)
	must.NoError(t, err)
	merged = DevConfig(nil).Merge(bad)
	must.NoError(t, merged.normalizeAddrs())
	_, err = convertServerConfig(merged)
	must.ErrorContains(t, err, "invalid trust domain")

	short, err := parseTestConfig(t, `
server {
  mtls {
    leaf_cert_ttl = "1m"
  }
}
`)
	must.NoError(t, err)
	merged = DevConfig(nil).Merge(short)
	must.NoError(t, merged.normalizeAddrs())
	_, err = convertServerConfig(merged)
	must.ErrorContains(t, err, "leaf_cert_ttl must be at least")
}

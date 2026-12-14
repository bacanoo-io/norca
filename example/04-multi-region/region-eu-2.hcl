# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# Region eu-2, federated with eu-1. Install as /etc/norca.d/region.hcl on
# the three nodes of eu-2, next to norca.hcl and node.hcl of 03-three-node
# (with the eu-2 addresses in node.hcl). Set it before the first start.
region = "eu-2"

tls {
  # norca tls cert create -server -region eu-2 ... (the same CA as eu-1)
  cert_file = "/etc/norca.d/tls/eu-2-server-norca.pem"
  key_file  = "/etc/norca.d/tls/eu-2-server-norca-key.pem"
}

server {
  # The eu-2 servers, plus one server of eu-1: joining it federates the
  # regions (all servers share one gossip pool, with the same encrypt key).
  server_join {
    retry_join = ["10.0.1.11", "10.0.1.12", "10.0.1.13", "10.0.0.11"] # CHANGE_ME
  }

  # Native mTLS: the own CA of eu-2, trust domain "eu-2.norca" (see
  # region-eu-1.hcl).

  # Applied by the eu-2 servers to the jobs they register (see region-eu-1.hcl).
  native_service_discovery {
    default_overflow_fraction = 0.2
  }
}

client {
  # The clients of eu-2 read the catalog with this token, a token of eu-2
  # with read-job (../policies/acl-catalog-read.hcl):
  #   norca acl token create -region eu-2 -name catalog-read -policy catalog-read
  # Without it the clients use their node identity.
  dns {
    token = "CHANGE_ME"
  }
}

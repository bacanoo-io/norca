# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# Region eu-2, a cluster of its own, built like eu-1 (see region-eu-1.hcl).
# Install as /etc/norca.d/region.hcl on the three nodes of eu-2, next to
# norca.hcl and node.hcl of 03-three-node (with the eu-2 addresses in
# node.hcl). Set it before the first start.
region = "eu-2"

tls {
  # The CA of eu-2 (eu-2/norca-agent-ca.pem) as
  # /etc/norca.d/tls/norca-agent-ca.pem, and the certificate of the node:
  # norca tls cert create -server -region eu-2 ...
  cert_file = "/etc/norca.d/tls/eu-2-server-norca.pem"
  key_file  = "/etc/norca.d/tls/eu-2-server-norca-key.pem"
}

server {
  # The gossip key of eu-2, not the one of eu-1.
  encrypt = "CHANGE_ME"

  # The eu-2 servers only.
  server_join {
    retry_join = ["10.0.1.11", "10.0.1.12", "10.0.1.13"] # CHANGE_ME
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
  #   eu2 acl token create -name catalog-read -policy catalog-read
  # Without it the clients use their node identity.
  dns {
    token = "CHANGE_ME"
  }
}

ui {
  # The web UI of eu-1, linked from the region switcher of the UI of eu-2.
  region_urls = {
    "eu-1" = "https://10.0.0.11:4646/ui" # CHANGE_ME
  }
}

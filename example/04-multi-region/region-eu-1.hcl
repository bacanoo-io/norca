# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# Region eu-1, a cluster of its own: its servers join only each other, and
# its ACL policies and tokens, namespaces and quotas are written in it.
# Install as /etc/norca.d/region.hcl on the three nodes of eu-1, next to
# norca.hcl and node.hcl of 03-three-node; the agent loads the files in
# lexical order, so this file overrides norca.hcl. Set it before the first
# start: the region of a server can't be changed later.
region = "eu-1"

tls {
  # The CA of eu-1 (eu-1/norca-agent-ca.pem) as
  # /etc/norca.d/tls/norca-agent-ca.pem, and the certificate of the node:
  # norca tls cert create -server -region eu-1 ...
  cert_file = "/etc/norca.d/tls/eu-1-server-norca.pem"
  key_file  = "/etc/norca.d/tls/eu-1-server-norca-key.pem"
}

server {
  # The gossip key of eu-1, the same on its three servers and on no other
  # region: norca operator gossip keyring generate
  encrypt = "CHANGE_ME"

  server_join {
    retry_join = ["10.0.0.11", "10.0.0.12", "10.0.0.13"] # CHANGE_ME
  }

  # Native mTLS is regional: the region runs its own CA, with the trust
  # domain "eu-1.norca" (the default "<region>.norca"), and trusts only it.

  # The default overflow fraction of discovery blocks is a setting of each
  # region: the servers of a region fill it in when they register a job
  # that doesn't set overflow_fraction.
  # Keep it equal in all regions unless a region should differ.
  native_service_discovery {
    default_overflow_fraction = 0.2
  }
}

ui {
  # The web UIs of the other regions: the region switcher of the UI links
  # to them. Each region has its own tokens, so a link opens the UI of the
  # region, where you sign in with a token of that region.
  region_urls = {
    "eu-2" = "https://10.0.1.11:4646/ui" # CHANGE_ME
  }
}

<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# 04 – Multi region

Two federated regions, for example one per cloud, each a three-node
cluster built like [03-three-node](../03-three-node/README.md): `eu-1`
(nodes `10.0.0.11`–`13`) and `eu-2` (nodes `10.0.1.11`–`13`),
connected by a VPN between the clouds. As in 03, each node of a region is
its own datacenter (`dc-a`, `dc-b`, `dc-c`, one per availability zone).
Every region is on its own: its own Raft, seal, secret store, ACL tokens and
policies, namespaces, quotas and backups; the outage of one region does not
stop the other. Nothing is replicated between the regions.

This shows: federated regions with requests forwarded by `-region`, one job per region
(the test application installed as a release in each region on its own),
native mTLS across regions through a gateway installed as a release in each
region, and per-region backups.

A third region is added the same way as `eu-2`.

## Prerequisites

- Everything of 03 in every region.
- The regions reach each other over the VPN on 4647 (RPC) and 4648 (gossip)
  between the servers (the system bus stays inside a region), 8443 (mTLS gateway)
  between the clients.
- One CA for both regions (the servers verify `server.<region>.norca`).
- The [global registry](../README.md#the-module-registry) of Rigger, which
  the servers of each region sync in step 6 (the `mtls-gateway` module).

## Files

| File | |
| --- | --- |
| [region-eu-1.hcl](region-eu-1.hcl) | Region, certificate and mTLS trust domain of the eu-1 nodes (`/etc/norca.d/region.hcl`) |
| [region-eu-2.hcl](region-eu-2.hcl) | Same for eu-2, with the join address in eu-1 and the catalog token of the clients |
| [quota-apps.hcl](quota-apps.hcl) | The quota of `apps` with a limit per region, applied in each region |
| [mtls-gateway.norca.hcl](mtls-gateway.norca.hcl) | The mTLS gateway of a region as a plain job (what the [mtls-gateway module](https://github.com/bacanoo-io/norca-registry/blob/main/modules/mtls-gateway/README.md) renders with its defaults) |
| [probe-eu-2.norca.hcl](probe-eu-2.norca.hcl) | The probe in eu-2, reading test-api of eu-1 |

## Steps

### 1. Certificates

As in 03, with one CA and a server certificate per node that names its
region:

```shell
norca tls ca create
# In a directory per node (eu-1: 10.0.0.11-13, eu-2: 10.0.1.11-13):
norca tls cert create -server -region eu-1 -ca ../norca-agent-ca.pem -key ../norca-agent-ca-key.pem \
  -additional-ipaddress 10.0.0.11     # eu-1-server-norca.pem, valid for server.eu-1.norca
norca tls cert create -server -region eu-2 -ca ../norca-agent-ca.pem -key ../norca-agent-ca-key.pem \
  -additional-ipaddress 10.0.1.11     # eu-2-server-norca.pem
```

Use the same gossip key (`server.encrypt`) in both regions: the servers of
a federation share one gossip pool.

### 2. Region eu-1

Install every eu-1 node as in 03 (step 2), with its `eu-1-server-norca*.pem`
in `/etc/norca.d/tls/` and `region-eu-1.hcl` as `/etc/norca.d/region.hcl`
before the first start, then:

```shell
export NORCA_ADDR=https://10.0.0.11:4646 NORCA_CACERT=$PWD/norca-agent-ca.pem
norca acl bootstrap                       # a token of eu-1
export NORCA_TOKEN=<Secret ID>
norca operator keyring rewrap -to shares  # shares of eu-1
norca operator unseal -server-id <name>   # the other two servers, three shares each
```

### 3. Region eu-2

Install every eu-2 node the same way (with its own `node.hcl` addresses and
`region-eu-2.hcl` as `region.hcl`). Its `retry_join` list contains a server
of eu-1, which federates the regions. eu-2 has its own ACL bootstrap, keyring
and shares; run the commands against a server of eu-2:

```shell
export NORCA_ADDR=https://10.0.1.11:4646
norca acl bootstrap                        # a token of eu-2
export NORCA_TOKEN_EU2=<Secret ID>
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca operator keyring rewrap -to shares   # shares of eu-2
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca operator unseal -server-id <name>    # the other two eu-2 servers
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca operator seal-status

# The catalog token of the eu-2 clients:
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca acl policy apply -description "Catalog read" catalog-read ../policies/acl-catalog-read.hcl
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca acl token create -name catalog-read -policy catalog-read
export NORCA_ADDR=https://10.0.0.11:4646
```

Put its secret ID into `region-eu-2.hcl` (`client.dns.token`) and restart
the eu-2 clients. A token is valid in its own region only; a request to
the other region is forwarded there with a token of that region:

```shell
norca server members                                    # the servers of both regions
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca status -region eu-2   # forwarded to eu-2
```

The native mTLS CAs of the regions trust each other (`mtls.federation`, a
trust domain shared by the federation):

```shell
norca operator api /v1/mtls/roots          # roots of eu-1 and eu-2, within a few minutes
```

### 4. Objects of each region

Namespaces, quotas, admission policies and secrets are regional: write them
in every region (with a GitOps repository bound in both regions, its
`regions/<region>.vars.hcl` files give the regions their own values):

```shell
norca quota apply quota-apps.hcl
norca namespace apply ../policies/namespace-apps.hcl
norca admission-policy apply ../policies/admission-apps.hcl
norca secret put -namespace apps test-app/db username=app password=-

export NORCA_TOKEN_EU1=$NORCA_TOKEN NORCA_TOKEN=$NORCA_TOKEN_EU2
norca quota apply -region eu-2 quota-apps.hcl
norca namespace apply -region eu-2 ../policies/namespace-apps.hcl
norca admission-policy apply -region eu-2 ../policies/admission-apps.hcl
norca secret put -region eu-2 -namespace apps test-app/db username=app password=-
export NORCA_TOKEN=$NORCA_TOKEN_EU1
```

### 5. test-app in each region

A job runs in one region. Rigger installs a release in one region too, so
each region gets its own release of test-app, with the values of
[03](../03-three-node/README.md) (`test-app.hcl`) and the failover list
explained below:

```shell
norca rigger install ../modules/test-app -name test-app -namespace apps -region eu-1 \
  -f ../03-three-node/test-app.hcl -var 'discovery_failover=["eu-1", "eu-2"]'
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca rigger install ../modules/test-app -name test-app -namespace apps -region eu-2 \
  -f ../03-three-node/test-app.hcl -var 'discovery_failover=["eu-1", "eu-2"]'
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca rigger release status test-app -namespace apps -region eu-2
```

The two jobs are independent: each region schedules and deploys its own,
Norca keeps no link between them, and a failure in one region does not touch
the other. A difference between the regions (a count, a datacenter, a
node pool) is a value of the install (`-var`, `-f`) or a variable of a job
file (`norca job run -var`, `-var-file`).

```shell
norca deployment list -region eu-1 -namespace apps
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca deployment list -region eu-2 -namespace apps
```

Discovery across regions (`discovery { prefer = "datacenter", min_local = 2,
failover = ["eu-1", "eu-2"] }`): lookups stay in the caller's region (own
datacenter first, then the rest of the region while the datacenter has fewer
than two healthy instances). Only when the caller's region has no healthy instance at
all, e.g. while every eu-2 instance fails its readiness check, the answer comes
from the next region of the list (the caller's own region is skipped). The
overflow fraction left unset in the job is filled in by each region's servers
from their own `native_service_discovery { default_overflow_fraction }`
(`region-eu-*.hcl`), so the jobs of the two regions can differ if the
settings do:

```shell
dig @127.0.0.1 -p 8600 test-app.service.apps.norca SRV   # on an eu-2 node: eu-2 instances
# no healthy instance in eu-2 -> the same query answers with the eu-1 instances
```

The answer carries the addresses of the other region; reaching them needs
routing between the regions or the mTLS gateway of step 6.

### 6. mTLS across regions

```shell
# A gateway in every region that offers services to the others (a system
# job on every node): the mtls-gateway module of the global registry. There
# is no install into several regions at once, so each region syncs the
# registry and gets its own release.
gateway='{"Release": "mtls-gateway", "Registry": "global", "Module": "norca/mtls-gateway", "Version": "~> 0.2"}'
norca rigger registry sync global -region eu-1
echo "$gateway" | norca operator api -region eu-1 -X PUT /v1/rigger/install
export NORCA_TOKEN=$NORCA_TOKEN_EU2
norca rigger registry sync global -region eu-2
echo "$gateway" | norca operator api -region eu-2 -X PUT /v1/rigger/install
export NORCA_TOKEN=$NORCA_TOKEN_EU1
# without the registry: norca job run -var region=eu-1 mtls-gateway.norca.hcl (and eu-2)

# test-api in eu-1 (behind its sidecar, values of 03), the probe in eu-2:
norca rigger install ../modules/test-app -name test-api -namespace apps -region eu-1 -f ../03-three-node/test-api.hcl
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca job run probe-eu-2.norca.hcl

# The intentions of the destination region decide.
norca service intention create -region eu-1 -namespace apps probe test-api
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca alloc logs -region eu-2 -namespace apps -task probe <probe alloc ID>    # "<h1>test-api</h1>"
```

The probe's sidecar connects to the gateway service of eu-1 (static port
8443 on the eu-1 nodes); the gateway forwards the TLS stream by its SNI name
`test-api.service.apps.eu-1.norca` to a sidecar of test-api without
terminating it.

Intentions are regional, as everything is, so the intention is created with
`-region eu-1`, where test-api runs; an intention in eu-2 has no effect on
it. See [authorization](https://github.com/bacanoo-io/norca-doc/blob/main/content/docs/features/native-mtls/sidecar-and-gateway.md#authorization).

### 7. Backups per region

The `backup` block of 03 is in every region; its prefix `norca/${region}`
keeps the backups of the regions apart in one bucket, and each region's
leader takes its own.

```shell
norca operator backup list -region eu-1
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca operator backup list -region eu-2
NORCA_TOKEN=$NORCA_TOKEN_EU2 norca operator backup save -region eu-2 -label note=after-federation
```

### 8. Observability per region

Secrets, catalogs and workload certificates are regional: run step 11 of
[03](../03-three-node/README.md#11-observability) in every region (`-region`
with every command), so each region has its own
OpenObserve and the collectors of a region export to it. The agent
configuration of 03 already has the `telemetry` block (`prometheus { enabled = true }`)
the collectors scrape; the mTLS gateways have metrics with
`envoy_task_enabled` and `metrics_enabled` of the mtls-gateway module.

### 9. Teardown

```shell
norca rigger release uninstall test-api -namespace apps -region eu-1
norca rigger release uninstall test-app -namespace apps -region eu-1
norca rigger release uninstall mtls-gateway -region eu-1
export NORCA_TOKEN=$NORCA_TOKEN_EU2
norca job stop -region eu-2 -namespace apps -purge probe
norca rigger release uninstall test-app -namespace apps -region eu-2
norca rigger release uninstall mtls-gateway -region eu-2
```

Then stop the agents of eu-2 and eu-1 as in 03.

## What to look at in the web UI

Either region's UI shows the whole federation:

- **Servers and regions**: both regions, their servers and leaders; the
  region switcher.
- **Deployments**: the deployment of test-app in each region, each with its
  own state.
- **Packages**: the releases of each region (`test-app` in both, `test-api`
  in eu-1, `mtls-gateway` in both); the
  [registries](../README.md#the-catalog-in-the-web-ui) are per region (sync
  `global` in each).
- **Intentions and rules**: the intention `probe → test-api` in eu-1.
- **Services** (per region): `mtls-gateway`, `test-api` in eu-1, `probe` in eu-2.
- **Backups** (per region).

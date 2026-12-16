<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# 04 – Multi region

Two regions, for example one per cloud, each a three-node cluster built
like [03-three-node](../03-three-node/README.md): `eu-1` (nodes
`10.0.0.11`–`13`) and `eu-2` (nodes `10.0.1.11`–`13`). As in 03, each node
of a region is its own datacenter (`dc-a`, `dc-b`, `dc-c`, one per
availability zone).

Every region is its own cluster: its own servers, gossip key and CA, Raft,
seal, secret store, ACL tokens and policies, namespaces, quotas and backups.
The servers of a region join only the servers of that region, and nothing
is replicated or forwarded between the regions: a request goes to an
address of the region it is for. The outage of one region does not stop
the other.

This shows: two independent regions run side by side, one job per region
(the test application installed as a release in each region on its own),
service discovery and native mTLS inside each region, per-region backups,
and the region switcher of the web UI. Service discovery and mTLS are
region-local: a lookup answers with the instances of one region, and a
workload certificate is trusted only in the region that issued it.

A third region is added the same way as `eu-2`.

## Prerequisites

- Everything of 03 in every region.
- The regions need no connection to each other. Your workstation reaches
  the HTTP API (4646) of both regions.

## Files

| File | |
| --- | --- |
| [region-eu-1.hcl](region-eu-1.hcl) | Region, certificate, gossip key, join list and UI links of the eu-1 nodes (`/etc/norca.d/region.hcl`) |
| [region-eu-2.hcl](region-eu-2.hcl) | Same for eu-2, with the catalog token of the clients |
| [quota-apps-eu-1.hcl](quota-apps-eu-1.hcl) | The quota of `apps` in eu-1 |
| [quota-apps-eu-2.hcl](quota-apps-eu-2.hcl) | The quota of `apps` in eu-2 |

## Steps

### 1. Certificates and gossip keys

Each region has its own CA and its own gossip key. In a directory per
region:

```shell
mkdir eu-1 eu-2
(cd eu-1 && norca tls ca create)    # eu-1/norca-agent-ca.pem
(cd eu-2 && norca tls ca create)    # eu-2/norca-agent-ca.pem
# In a directory per node (eu-1: 10.0.0.11-13, eu-2: 10.0.1.11-13):
norca tls cert create -server -region eu-1 -ca ../eu-1/norca-agent-ca.pem -key ../eu-1/norca-agent-ca-key.pem \
  -additional-ipaddress 10.0.0.11     # eu-1-server-norca.pem, valid for server.eu-1.norca
norca tls cert create -server -region eu-2 -ca ../eu-2/norca-agent-ca.pem -key ../eu-2/norca-agent-ca-key.pem \
  -additional-ipaddress 10.0.1.11     # eu-2-server-norca.pem
norca operator gossip keyring generate  # server.encrypt of eu-1
norca operator gossip keyring generate  # server.encrypt of eu-2
```

The CLI talks to one region at a time: point it at an address of the
region. Two shell functions keep the regions apart (the tokens are set in
steps 2 and 3):

```shell
eu1() { NORCA_ADDR=https://10.0.0.11:4646 NORCA_CACERT=$PWD/eu-1/norca-agent-ca.pem NORCA_TOKEN=$NORCA_TOKEN_EU1 norca "$@"; }
eu2() { NORCA_ADDR=https://10.0.1.11:4646 NORCA_CACERT=$PWD/eu-2/norca-agent-ca.pem NORCA_TOKEN=$NORCA_TOKEN_EU2 norca "$@"; }
```

A request that names the other region with `-region` is refused: the
answer says to send it to an address of that region.

### 2. Region eu-1

Install every eu-1 node as in 03 (step 2), with the CA of eu-1 as
`/etc/norca.d/tls/norca-agent-ca.pem`, its `eu-1-server-norca*.pem` in
`/etc/norca.d/tls/` and `region-eu-1.hcl` (with the gossip key of eu-1) as
`/etc/norca.d/region.hcl` before the first start, then:

```shell
eu1 acl bootstrap                         # a token of eu-1
export NORCA_TOKEN_EU1=<Secret ID>
eu1 operator keyring rewrap -to shares    # shares of eu-1
eu1 operator unseal -server-id <name>     # the other two servers, three shares each
eu1 server members                        # the three servers of eu-1
```

### 3. Region eu-2

Install every eu-2 node the same way, with the CA of eu-2, its own
`node.hcl` addresses and `region-eu-2.hcl` (with the gossip key of eu-2) as
`region.hcl`. eu-2 has its own ACL bootstrap, keyring and shares:

```shell
eu2 acl bootstrap                          # a token of eu-2
export NORCA_TOKEN_EU2=<Secret ID>
eu2 operator keyring rewrap -to shares     # shares of eu-2
eu2 operator unseal -server-id <name>      # the other two eu-2 servers
eu2 operator seal-status
eu2 server members                         # the three servers of eu-2

# The catalog token of the eu-2 clients:
eu2 acl policy apply -description "Catalog read" catalog-read ../policies/acl-catalog-read.hcl
eu2 acl token create -name catalog-read -policy catalog-read
```

Put its secret ID into `region-eu-2.hcl` (`client.dns.token`) and restart
the eu-2 clients. A token is valid in its own region only.

Each region runs its own native mTLS CA and trusts only it:

```shell
eu1 operator api /v1/mtls/roots   # the CA of eu-1
eu2 operator api /v1/mtls/roots   # the CA of eu-2
```

### 4. Objects of each region

Namespaces, quotas, admission policies and secrets are regional: write them
in every region (with a GitOps repository bound in both regions, its
`regions/<region>.vars.hcl` files give the regions their own values). A
quota holds the limit of its own region only:

```shell
eu1 quota apply quota-apps-eu-1.hcl
eu1 namespace apply ../policies/namespace-apps.hcl
eu1 admission-policy apply ../policies/admission-apps.hcl
eu1 secret put -namespace apps test-app/db username=app password=-

eu2 quota apply quota-apps-eu-2.hcl
eu2 namespace apply ../policies/namespace-apps.hcl
eu2 admission-policy apply ../policies/admission-apps.hcl
eu2 secret put -namespace apps test-app/db username=app password=-
```

### 5. test-app in each region

A job runs in one region. Rigger installs a release in one region too, so
each region gets its own release of test-app, with the values of
[03](../03-three-node/README.md) (`test-app.hcl`):

```shell
eu1 norca rigger install ../modules/test-app -name test-app -namespace apps -f ../03-three-node/test-app.hcl
eu2 norca rigger install ../modules/test-app -name test-app -namespace apps -f ../03-three-node/test-app.hcl
eu2 norca rigger release status test-app -namespace apps
```

The two jobs are independent: each region schedules and deploys its own,
Norca keeps no link between them, and a failure in one region does not touch
the other. A difference between the regions (a count, a datacenter, a
node pool) is a value of the install (`-var`, `-f`) or a variable of a job
file (`norca job run -var`, `-var-file`).

```shell
eu1 deployment list -namespace apps
eu2 deployment list -namespace apps
```

Discovery is regional (`discovery { prefer = "datacenter", min_local = 2 }`
of 03): a lookup answers with the instances of the caller's region (own
datacenter first, then the rest of the region while the datacenter has fewer
than two healthy instances). When the caller's region has no healthy
instance, e.g. while every eu-2 instance fails its readiness check, the
answer is empty; it never comes from the other region. The overflow fraction
left unset in the job is filled in by each region's servers from their own
`native_service_discovery { default_overflow_fraction }`
(`region-eu-*.hcl`), so the jobs of the two regions can differ if the
settings do:

```shell
dig @127.0.0.1 -p 8600 test-app.service.apps.norca SRV        # on an eu-2 node: eu-2 instances
# no healthy instance in eu-2 -> NXDOMAIN
dig @127.0.0.1 -p 8600 test-app.service.apps.eu-1.norca SRV   # on an eu-2 node: REFUSED
```

A DNS name that names another region (or, with `datacenter_is_region`, a
`.consul` name of another datacenter) is refused: the DNS server of a client
answers only for its own region.

A job that names failover regions in a `discovery` block is refused when it
is parsed or registered.

### 6. Native mTLS in each region

Native mTLS works inside a region: the sidecars of a region connect to the
services of the same region, with certificates of its CA, and the
intentions of the region decide. Run step 6 of
[03](../03-three-node/README.md#6-native-mtls-test-api-probe-and-intentions)
in each region:

```shell
eu1 norca rigger install ../modules/test-app -name test-api -namespace apps -f ../03-three-node/test-api.hcl
eu1 job run ../03-three-node/probe.norca.hcl
eu1 service intention create -namespace apps probe test-api

eu2 norca rigger install ../modules/test-app -name test-api -namespace apps -f ../03-three-node/test-api.hcl
eu2 job run ../03-three-node/probe.norca.hcl
eu2 service intention create -namespace apps probe test-api
eu2 alloc logs -namespace apps -task probe <probe alloc ID>    # "<h1>test-api</h1>"
```

The probe of each region reaches the test-api of its own region. Intentions
are regional, as everything is: an intention in eu-2 has no effect in eu-1.
An mtls `upstream` names a service of the job's region; one that names a
`region` or a `gateway` is refused when the job is parsed or registered, as
is an mtls block in mode `gateway`.

### 7. Backups per region

The `backup` block of 03 is in every region; its prefix `norca/${region}`
keeps the backups of the regions apart in one bucket, and each region's
leader takes its own.

```shell
eu1 operator backup list
eu2 operator backup list
eu2 operator backup save -label note=after-setup
```

### 8. Observability per region

Secrets, catalogs and workload certificates are regional: run step 11 of
[03](../03-three-node/README.md#11-observability) in every region (with
`eu1` and `eu2` in place of `norca`), so each region has its own
OpenObserve and the collectors of a region export to it. The agent
configuration of 03 already has the `telemetry` block (`prometheus { enabled = true }`)
the collectors scrape.

### 9. Teardown

```shell
eu1 job stop -namespace apps -purge probe
eu1 norca rigger release uninstall test-api -namespace apps
eu1 norca rigger release uninstall test-app -namespace apps
eu2 job stop -namespace apps -purge probe
eu2 norca rigger release uninstall test-api -namespace apps
eu2 norca rigger release uninstall test-app -namespace apps
```

Then stop the agents of eu-2 and eu-1 as in 03.

## What to look at in the web UI

The UI of a region shows that region only. Open each with its own token:

- **Region switcher** (top bar): `ui { region_urls }` of `region-eu-*.hcl`
  links each UI to the other; a link opens the UI of the other region in
  the same tab, where you sign in with a token of that region.
- **Servers**: the three servers of the region and its leader.
- **Deployments**: the deployment of test-app of the region.
- **Packages**: the releases of the region (`test-app` and `test-api`); the
  [registries](../README.md#the-catalog-in-the-web-ui) are per region.
- **Intentions and rules**: the intention `probe → test-api` of the region.
- **Services**: `test-app`, `test-api` and `probe` of the region.
- **Backups**: the backups of the region.

<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Region links: service connections between independent regions (design)

Status: design approved by the maintainer on 2026-12-15 (implementation with Opus 5.5, high effort). **Phase a is built:** the module `region-link` 0.1.0 of 2026-12-17. Version 0.2.0 of 2026-12-18 replaced the exchange of the CA roots by hand and the link table in the job, see [region-link-dynamic.md](region-link-dynamic.md). The text below is the design as it was written before that.

## Intent

Every Norca region is now its own cluster. There is no Serf between regions, no `-region` forwarding, and
workload mTLS and service discovery are region-local. Some workloads still need to reach a service in
another region:
- the master-to-master replication of a database between two regions;
- an application that writes into several regions, for example an admin application that sends a write
  to region x and region x+1 directly.

A region link carries such a connection: an explicitly exported service of one region, reachable from
named other regions, without joining the regions' control planes. The model follows the Kubernetes
Multi-Cluster Services idea (export / import), without its shared cluster set.

## Goals

- **Explicit export and import.** A region exports a service by name to named peer regions. A peer region
  imports it and sees a local service, for example `us-postgres`, which local workloads reach through
  local DNS and discovery.
- **Any TCP protocol.** Database replication and other non-HTTP traffic must pass.
- **Region-link authorization.** The receiving region admits a peer region's link, not individual remote
  workloads. In the calling region, local intentions decide which local services may use an import.
- **No shared trust root, no shared token, no secret moved between regions.** Only the public CA bundles
  travel, through git.
- **Configuration as code.** The links of every region live in one GitOps repository; the differences
  between regions are in `regions/<region>.vars.hcl`.

## Non-goals

- **Failover between regions.** If every datacenter of a region is down, another region does not take over
  its traffic.
- Automatic discovery of the services of other regions. A peer's gateway address and its exported service
  names are configured.
- A global entry point for end users (GSLB, a global L7 load balancer). That is a separate topic.
- Replicating Norca configuration between regions. The "one write, one region" rule of the patent note
  (`patent-review-2026-11-26.md`, section 13) stays: a region link carries application traffic only.

## Anti-goals

These would count as failures even if the link worked:
- trusting another region's whole workload CA for ordinary mesh traffic, which would bring back the root
  federation removed in task N5;
- a link that lets every workload of the calling region through, regardless of the local intentions;
- a control channel between regions: one region's servers telling another's what to run.

## Approaches considered

1. **A region-link gateway built from existing pieces (chosen, phase a).** An Envoy-based gateway job per
   region, shipped as a registry module. No change, or a minimal one, to the Norca core.
2. **Built-in links (phase b, later).** An `export` setting on the jobspec `service` block, a link object
   with its own API, CLI and UI view, and the gateway injected by the servers. More convenient and checked
   at registration, but a larger core change. The maintainer decided to start with (1) and introduce (2)
   later, growing from (1).
3. **Network level (WireGuard/VPN) plus external services.** No per-service authorization and IP
   management by hand. Kept as an option for users, not built.
4. **An application router network (Skupper-like).** New software to maintain. Not chosen.

The receiving side admits per region link (decided). Per-workload authorization across regions was
rejected: it needs the receiving region to trust the calling region's workload identities, a narrowed
root federation.

## Design of phase a: the `region-link` module

One release of `norca/region-link` per region, in a namespace chosen by the user (default `default`).
The job has **two groups**, `inbound` and `outbound`. The workload identity of Norca is per group
(`spiffe://<trust domain>/ns/<ns>/job/<job>/group/<group>`), so two groups give the two directions
separate identities:
- the `outbound` identity is the link client identity a peer admits;
- the `inbound` identity is the one the receiving region's intentions name, and the one a caller
  verifies.

Every sidecar-mode service gets its own injected Envoy task (`job_endpoint_hook_mtls.go`). The outbound
group therefore runs one sidecar Envoy per import (about 128 MB each). This is accepted in phase a;
phase b may merge them.

*Calls made in review (2026-12-15), the maintainer may correct them:*
- **Groups.** Two groups instead of one, for the separate identities.
- **Core changes.** Small Norca core changes are allowed in phase a only where the module cannot work
  without them. Each one is named in the plan.
- **Peer identity.** The peer's identity (namespace, job, group) is configured per peer, with defaults
  from the module's own defaults (`default`, `region-link`, `outbound` / `inbound`).
- **Stricter routing.** A peer is refused an export whose `peers` list does not name it: one filter chain
  per export and peer, each matching that peer's CA and SPIFFE ID.
- **Several peer addresses.** A peer gateway address is a list of `host:port` (or a DNS name).
  The outbound cluster balances and health-checks within that peer region. This is not failover between
  regions.
- **How the caller verifies the peer gateway.** By its SPIFFE URI SAN (the peer's `inbound` identity),
  against the peer CA bundle. Not by a DNS name, so no new SAN and no core change.
- **Mesh clients only.** An import is used only by mesh clients through their own sidecar upstream, so
  the local intentions always apply. Plain-DNS access without a sidecar would bypass them (an anti-goal),
  so it is not offered.

### Inbound (exports)

- In the `inbound` group, the **link Envoy** task is defined by the module (like the old `envoy_task_enabled` path of
  `mtls-gateway`). It listens on one static port on the gateway nodes.
- The task's service uses `mtls { mode = "app" }`. The task therefore gets its workload certificate, key and
  the own region's bundle in `secrets/mtls` (`NORCA_MTLS_CERT_FILE`, ...), issued by the own region's CA
  with the SPIFFE ID of the link gateway.
- **Admission:** the listener requires a client certificate that chains to one of the configured peer CA
  bundles, and whose SPIFFE ID is the peer region's link gateway identity. This applies to this listener
  only; nothing else in the region trusts the peer CA.
- **Routing:** by SNI. The SNI name is `<export>.<own region>.link`. The builder may pick another scheme,
  but it must name both the export and the receiving region.
- **To the local service:** the `inbound` group also has a service in `mtls { mode = "sidecar" }` with one
  upstream per exported local service. Norca injects the sidecar Envoy, which originates mesh mTLS as the
  link gateway identity. The receiving region's intentions therefore decide whether the link gateway may
  reach `postgres`. The link Envoy forwards each SNI route to the matching local upstream port.

### Outbound (imports)

- In the `outbound` group, for each import, for example `postgres` of peer `us`, the module registers a
  local service named
  `<peer>-<service>` (`us-postgres`) in `mtls { mode = "sidecar" }`.
- Norca injects the sidecar, which terminates local mesh mTLS and enforces the **local intentions** of
  `us-postgres` (`client/mtlsproxy/rbac.go`). That is the calling side's per-service control.
- The sidecar forwards to its service's local port, where the outbound link Envoy listens: one
  loopback port per import, declared by the module.
- The outbound link Envoy (a module-defined task in mode `app`, with the `outbound` identity's certificate)
  takes the stream. The link Envoy originates TLS to the peer's gateway
  address with its own workload certificate as the client certificate, the SNI of the export, and the
  peer region's CA bundle to verify the peer gateway.

### Configuration (module variables)

- `exports`: a list of `{ name, service, peers = [regions] }`.
- `imports`: a list of `{ peer, service, local_name (default "<peer>-<service>"), addresses = ["host:port", ...] }`.
- `peers`: a map from peer region to `{ ca_bundle (PEM of its mTLS roots, public), trust_domain (default
  "<region>.norca"), namespace, job, inbound_group, outbound_group }` (defaults as above).
- Usual job settings: node pool, datacenters, count, port, host network, Envoy image, binary and
  resources.

A stack in the GitOps repository installs the module in every region. The per-region lists go in
`regions/<region>.vars.hcl`.

### Certificate rotation

- The link Envoy re-reads its certificate and the bundle on renewal, through the mtls hook's change mode.
- A CA rotation must not interrupt a link (maintainer, 2026-12-17). Norca gets a two-step rotation,
  the one core change of phase a: **prepare** puts the new CA into the region's trust bundle without
  signing with it; **activate** makes it sign and retires the old one. Between the two, the new root goes
  into git and every peer applies it, so the peer already trusts the certificates issued after the
  activation. The automatic rotation prepares at two thirds of the CA lifetime and activates after
  `ca_activation_delay` (default 30 days; 0 keeps the one-step rotation). The one-step `rotate` stays and
  interrupts the links; a trust domain change stays one step.
- `norca mtls roots -pem` exports a region's roots (active, prepared, retired) to a PEM file for git.

### Observability

The link Envoy exposes its statistics like the old gateway did: a `<service>-metrics` service when
`metrics_enabled`. The `otel-collector` module may scrape it again, under a new variable.

## Phase b, later (outline only)

- A jobspec `service { export { peers = [...] } }` setting, and an import object or block, validated at
  registration.
- The servers inject the link Envoy, as they inject sidecars today.
- CLI and UI views of the exports, imports and the state of each link.
- The module of phase a stays usable. Phase b reads the same variables or migrates them.

## Constraints

- No cross-region control traffic of Norca itself. The link carries workload traffic only.
- `mtls { mode = "gateway" }` stays refused. The module uses the modes `app` and `sidecar`.
- Envoy is not distributed by Norca. The nodes pull the image or run an installed binary, as with the
  sidecar.
- One write, one region: every release of the module is installed per region. No install into several
  regions in one request.

## Left to the builder

- The exact SNI scheme and the Envoy configuration (static file with file-based SDS, or another way).
- How the link Envoy hands a stream to the import sidecar and receives it from the export upstreams
  (ports, loopback), within one group.
- Whether any small core change is needed: for example, if a task in mode `app` cannot also own a
  sidecar-mode service in the same group, or if a template lookup is missing.
- Tests: the module test (`rigger module test`), and a lab case on the lab's two independent regions
  (the `multiregion` case after task L2 of the federation removal):
  - the replication of a small database across a link;
  - a link refused without the peer CA;
  - a peer refused an export that does not list it;
  - a local caller refused without an intention.
- Delivery: the module in norca-registry (the maintainer signs it), a docs page in norca-doc, and the lab
  case in norca-lab.

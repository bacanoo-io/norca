# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

"""Assign the packages (and the files of the split packages) of the norca
directory to review blocks, compute the block sizes and the block
dependencies, check the order rule and write the CSV.

Usage: python blocks.py <pkgs.json> <norca dir> <out csv>
"""
import csv, fnmatch, json, os, sys
from collections import defaultdict

PK = json.load(open(sys.argv[1], encoding="utf-8"))
ROOT = sys.argv[2]
P = "github.com/bacanoo-io/norca/norca"

def rel(ip):
    if ip == P:
        return "."
    return ip[len(P) + 1:]

# id, stage, name, package patterns ("x/..." = subtree)
BLOCKS = [
    ("B01", 1, "Core helpers and libraries", [
        "helper", "helper/pointer", "helper/uuid", "helper/crypto", "helper/args", "helper/flags",
        "helper/flatmap", "helper/iterator", "helper/ipaddr", "helper/codec", "helper/discover",
        "helper/envoy", "helper/gated-writer", "helper/logging", "helper/clienv",
        "helper/constraints/...", "helper/broker", "helper/useragent", "helper/redact", "helper/stats",
        "helper/testlog", "helper/winsvc", "helper/subproc", "helper/mount", "helper/diskusage",
        "version", "ci", "lib/lang", "lib/file", "lib/kheap", "lib/cpuset", "acl",
        "helper/escapingfs", "helper/escapingio", "helper/noxssrw", "helper/users", "helper/users/dynamic",
        "helper/defaultroute", "helper/connprefix", "helper/bufconndialer", "helper/grpc-middleware/...",
        "helper/tpmkey", "helper/tpmkey/...", "client/lib/fifo", "client/lib/cpustats", "client/lib/nsutil",
        "client/lib/streamframer", "command/agent/host", "command/agent/pprof", "command/agent/monitor",
        "drivers/shared/capabilities", "helper/telemetry/otlptest", "plugins/shared/structs", "plugins/shared/structs/...",
        "plugins/shared/hclspec", "plugins/base/structs"]),
    ("B02", 1, "Local storage engines", [
        "helper/badgerdb", "helper/raftbadger", "helper/snapshot", "internal/tstorage", "internal/tstorage/...",
        "helper/consulkv"]),
    ("B03", 1, "Secret store core (uBixVault subtree)", ["secretstore/ubix/...", "tools/ubixsync"]),
    ("B04", 1, "API client module", ["api", "api/...", "compat/upstreamapi"]),
    ("B05", 1, "Build tools and generators", ["tools/cl-entry", "tools/ec2info", "tools/logcheck", "tools/logcheck/...",
                                               "tools/missing", "tools/thirdparty"]),
    ("B06", 2, "Spec parsers and controller SDK", [
        "jobspec", "jobspec2", "jobspec2/...", "helper/externalspec", "helper/resourcespec", "controller", "controller/..."]),
    ("B07", 2, "structs: core model (jobs, nodes, allocs, resources)", []),
    ("B08", 2, "structs: services, CSI, ACL, diff, events", []),
    ("B09", 2, "structs: Norca platform types", []),
    ("B10", 3, "Shared config, TLS, RPC pool, telemetry, auth", [
        "norca/structs/config", "helper/tlsutil", "helper/pool", "helper/telemetry", "lib/auth", "lib/auth/...",
        "lib/delayheap", "helper/boltdd"]),
    ("B11", 3, "Policy engines: admission, object schema, seal, secret engines", [
        "norca/admission", "norca/objectschema", "helper/objectlint", "norca/secretengine", "norca/seal"]),
    ("B12", 3, "System bus, event stream and metrics store", ["norca/bus", "norca/stream", "norca/metricsstore"]),
    ("B13", 3, "Plugin SDK: base, device, CSI, logmon", [
        "plugins/base", "plugins/base/proto",
        "helper/pluginutils/grpcutils", "helper/pluginutils/hclspecutils", "plugins/device", "plugins/device/proto",
        "plugins/device/cmd/example",
        "plugins/csi", "plugins/csi/...", "client/logmon", "client/logmon/...", "drivers/docker/docklog",
        "drivers/docker/docklog/..."]),
    ("B14", 3, "Test fixtures with non-test code", ["testutil", "norca/mock"]),
    ("B15", 4, "State store: schema, core tables, event publication", ["norca/state/indexer", "norca/state/paginator"]),
    ("B16", 4, "State store: Norca tables", []),
    ("B17", 4, "Client base: structs, allocdir, cgroups, plugin managers", [
        "client/lib/cgutil", "client/lib/resources", "client/stats", "client/structs", "client/allocdir",
        "client/allocdir/...", "client/dynamicplugins", "client/pluginmanager", "client/pluginmanager/csimanager",
        "client/servers", "client/discovery", "client/dns", "client/consul", "client/interfaces",
        "client/allocrunner/taskrunner/interfaces", "client/allocrunner/state", "client/externalsvc",
        "client/testutil", "client/devicemanager/state", "client/pluginmanager/drivermanager/state",
        "client/allocrunner/netpolicy"]),
    ("B18", 5, "Scheduler", ["scheduler"]),
    ("B19", 5, "Leader-side watchers, backup and secret storage", [
        "norca/deploymentwatcher", "norca/drainer", "norca/volumewatcher", "norca/objectgc", "norca/backup",
        "norca/backup/...", "secretstore"]),
    ("B20", 5, "Driver interface, task env, service registration, Consul glue", [
        "plugins/drivers", "plugins/drivers/...", "client/taskenv", "client/serviceregistration",
        "client/serviceregistration/checks", "client/serviceregistration/mock", "command/agent/consul",
        "drivers/shared/eventer", "drivers/shared/hostnames", "drivers/shared/resolvconf",
        "helper/pluginutils/hclutils", "helper/pluginutils/loader", "helper/pluginutils/singleton", "plugins",
        "plugins/shared/cmd/...", "helper/testtask", "client/appmetrics", "client/allocrunner/taskrunner/restarts",
        "client/allocrunner/taskrunner/state", "plugins/device/cmd/example/cmd"]),
    ("B21", 5, "Autoscaler", ["norca/autoscaler", "norca/autoscaler/..."]),
    ("B25", 5, "Rebalancer controller", ["norca/rebalancer"]),
    ("B22", 6, "Executor and exec-family drivers", [
        "drivers/shared/executor", "drivers/shared/executor/...", "drivers/exec", "drivers/exec2/...", "drivers/java",
        "drivers/qemu", "drivers/rawexec", "drivers/mock"]),
    ("B23", 6, "Docker driver, plugin catalog, driver and device managers", [
        "drivers/docker", "drivers/docker/util", "drivers/docker/cmd", "helper/pluginutils/catalog",
        "client/pluginmanager/drivermanager", "client/devicemanager"]),
    ("B24", 6, "Client state DB, checks store, health", [
        "client/state", "client/serviceregistration/checks/checkstore", "client/serviceregistration/nsd",
        "client/serviceregistration/wrapper", "client/allochealth", "client/allocrunner/interfaces"]),
    ("S1", 7, "Server: core, RPC, Raft, Serf, leader, autopilot", []),
    ("S2", 7, "Server: security (ACL, keyring, mTLS, certificates, seal, secrets, Vault, Consul KV)", []),
    ("S3", 7, "Server: evaluation pipeline and cluster endpoints", []),
    ("S4", 7, "Server: job, service, CSI, variable and search endpoints", []),
    ("S5", 7, "Server: FSM, Raft apply, snapshots", []),
    ("S6", 7, "Server: platform endpoints (objects, operators, bus, CDC, metrics, quotas, tenants)", []),
    ("S7", 7, "Server: backup, restore and snapshot operators", []),
    ("S8", 7, "Server: releases and Rigger", []),
    ("C1", 8, "Client services: config, fingerprint, secrets, compat APIs, mTLS proxy", [
        "client/config", "client/fingerprint", "client/secrets", "client/vaultclient", "client/vaultcompat",
        "client/consulcompat", "client/mtlsproxy", "client/allocwatcher", "client/allocrunner/taskrunner/getter",
        "client/allocrunner/taskrunner/template"]),
    ("C2", 8, "Task runner", ["client/allocrunner/taskrunner"]),
    ("C3", 8, "Alloc runner, network policy, task lifecycle", [
        "client/allocrunner", "client/allocrunner/tasklifecycle"]),
    ("C4", 8, "Client agent", ["client"]),
    ("A1", 9, "Agent: config, setup and lifecycle", ["helper/raftutil"]),
    ("A2", 9, "Agent: HTTP server and handlers", ["internal/testing/apitests"]),
    ("L1", 10, "CLI: core and workload commands", ["command/asset", "command/ui"]),
    ("L2", 10, "CLI: security and resource commands", []),
    ("L3", 10, "CLI: operator and platform commands, command registry, main", ["."]),
    ("E1", 11, "E2E framework, suites and benchmarks", ["e2e", "e2e/...", "internal/benchmarks/...", "scheduler/benchmarks"]),
]

# split packages: pkg -> list of (block, [file patterns]); last entry is the default
SPLIT = {
    "norca/structs": [
        ("B08", ["services.go", "service_*.go", "checks.go", "check_roles.go", "csi*.go", "volumes.go", "diff*.go",
                 "acl.go", "discovery.go", "search.go", "variables.go", "keyring.go", "event*.go", "operator.go",
                 "connect.go", "consul*.go", "vault.go", "workload_id.go", "streaming_rpc.go", "handlers.go",
                 "secrets_vaultcompat.go"]),
        ("B09", ["admission.go", "app_metrics.go", "autoscaler_usage.go", "backup.go", "bus.go", "cdc.go",
                 "certificates.go", "disruption.go", "gate.go", "metrics_*.go", "mtls.go", "network_policy.go",
                 "node_resync.go", "objects*.go", "quota.go", "release*.go", "restore_reconcile.go", "rigger_*.go",
                 "scaling_*.go", "seal.go", "secret_engine.go", "secret_store.go", "secrets.go", "secrets_delivery.go",
                 "tenants.go", "node_scaling.go", "server_role.go", "extensions.go",
                 "rebalance*.go"]),
        ("B07", ["*"]),
    ],
    "norca/state": [
        ("B16", ["events_norca.go", "events_quota.go", "state_store_admission.go", "state_store_backup.go",
                 "state_store_certificates.go", "state_store_disruption.go", "state_store_mtls.go",
                 "state_store_network_policy.go", "state_store_node_resync.go", "state_store_object*.go",
                 "state_store_quota.go", "state_store_restore*.go", "state_store_rigger_stack.go", "state_store_seal.go",
                 "state_store_secret*.go"]),
        ("B15", ["*"]),
    ],
    "norca": [
        ("S5", ["fsm*.go", "raft_store.go", "node_resync.go", "index_check.go"]),
        ("S2", ["acl.go", "acl_endpoint*.go", "encrypter*.go", "keyring_endpoint.go", "mtls_*.go", "certificate_*.go",
                "seal_*.go", "operator_endpoint_seal.go", "secret_store.go", "secrets_*.go", "vault.go",
                "vault_testing.go", "consul*.go", "audit.go", "alloc_endpoint_exec_policies.go"]),
        ("S3", ["eval_broker.go", "blocked_evals*.go", "plan_*.go", "worker*.go", "eval_endpoint.go", "core_sched.go",
                "periodic*.go", "deployment_*.go", "drainer_shims.go", "disruption.go", "scaled_groups.go",
                "objectgc_server.go", "node_endpoint.go", "node_pool_endpoint*.go", "alloc_endpoint.go",
                "client_*_endpoint.go", "heartbeat.go", "timetable*.go",
                "rebalancer_server.go", "operator_rebalancer_endpoint.go", "client_alloc_snapshot.go"]),
        ("S4", ["job_endpoint*.go", "csi_*.go", "volume_request_*.go", "resource_claims.go", "service_registration_*.go",
                "service_external*.go", "service_intention_endpoint.go", "search_endpoint*.go", "namespace_endpoint.go",
                "scaling_endpoint.go", "variables_endpoint*.go", "event_endpoint.go"]),
        ("S6", ["object_*.go", "operators.go", "operator_bus_endpoint.go", "cdc*.go", "bus_*.go", "metrics_*.go",
                "autoscaler_*.go", "admission_policy_endpoint.go", "network_policy_endpoint.go", "quota_endpoint.go",
                "nodescaling_kinds.go", "tenant_checks.go", "tenant_kinds.go", "tenant_operator.go"]),
        ("S7", ["backup_*.go", "restore_reconcile.go", "snapshot_*.go", "tenant_restore.go", "keyring_endpoint_restore.go",
                "operator_endpoint.go"]),
        ("S8", ["release_*.go", "rigger_*.go"]),
        ("S1", ["*"]),
    ],
    "command/agent": [
        ("A1", ["agent.go", "command.go", "command_otlp.go", "config*.go", "keyring.go", "log_*.go", "syslog.go",
                "retry_join.go", "plugins.go", "consul_compat_loop.go", "testagent*.go", "bindata_assetfs.go",
                "stub_asset.go", "helpers.go"]),
        ("A2", ["*"]),
    ],
    "command": [
        ("L2", ["acl*.go", "namespace*.go", "quota*.go", "var*.go", "secret*.go", "tls*.go", "mtls*.go",
                "certificate*.go", "login.go", "network_policy*.go", "service*.go", "admission_policy*.go"]),
        ("L3", ["operator*.go", "object*.go", "rigger*.go", "cdc.go", "server*.go", "system*.go", "event.go",
                "metrics.go", "config*.go", "commands*.go"]),
        ("L1", ["*"]),
    ],
}
ORDER = [b[0] for b in BLOCKS]
IDX = {b: i for i, b in enumerate(ORDER)}
META = {b[0]: b for b in BLOCKS}

def lines(path):
    with open(path, encoding="utf-8", errors="replace") as f:
        return f.read().count("\n")

pkg_block = {}
for b in BLOCKS:
    for pat in b[3]:
        for ip in PK:
            r = rel(ip)
            if r in SPLIT:
                continue
            if pat.endswith("/..."):
                ok = r.startswith(pat[:-4] + "/")
            else:
                ok = r == pat
            if ok and r not in pkg_block:
                pkg_block[r] = b[0]

unassigned = [rel(ip) for ip in PK if rel(ip) not in pkg_block and rel(ip) not in SPLIT]
if unassigned:
    print("UNASSIGNED:", unassigned)

stats = defaultdict(lambda: {"nt": 0, "t": 0, "g": 0, "pkgs": []})
for ip, x in PK.items():
    r = rel(ip)
    if r in SPLIT:
        d = os.path.join(ROOT, r) if r != "." else ROOT
        files = sorted(f for f in os.listdir(d) if f.endswith(".go"))
        nontest = [f for f in files if not f.endswith("_test.go")]
        tests = [f for f in files if f.endswith("_test.go")]
        fb = {}
        for f in nontest:
            for blk, pats in SPLIT[r]:
                if any(fnmatch.fnmatch(f, p) for p in pats):
                    fb[f] = blk
                    break
        for f in nontest:
            n = lines(os.path.join(d, f))
            if f in x["genfiles"]:
                stats[fb[f]]["g"] += n
            else:
                stats[fb[f]]["nt"] += n
        for tf in tests:
            base = tf[:-8]
            # longest non-test file base that prefixes the test base
            cands = [f for f in nontest if base == f[:-3] or base.startswith(f[:-3] + "_")]
            blk = fb[max(cands, key=len)] if cands else SPLIT[r][-1][0]
            stats[blk]["t"] += lines(os.path.join(d, tf))
        for blk in {fb[f] for f in nontest}:
            stats[blk]["pkgs"].append(r + " (part)")
        x["_fileblocks"] = fb
    else:
        b = pkg_block[r]
        stats[b]["nt"] += x["nontest"]; stats[b]["t"] += x["test"]; stats[b]["g"] += x["gen"]
        stats[b]["pkgs"].append(r)

def blocks_of(r):
    if r in SPLIT:
        return {blk for blk, _ in SPLIT[r]}
    return {pkg_block[r]}

# block deps from package imports (production imports only)
deps = defaultdict(set)
tdeps = defaultdict(set)
for ip, x in PK.items():
    r = rel(ip)
    mine = blocks_of(r)
    for imp in x["imports"]:
        for tb in blocks_of(rel(imp)):
            for mb in mine:
                if tb != mb:
                    deps[mb].add(tb)
    for imp in x["testimports"]:
        for tb in blocks_of(rel(imp)):
            for mb in mine:
                if tb != mb:
                    tdeps[mb].add(tb)
# within a split package: a part depends on the earlier parts (by review order)
for r, parts in SPLIT.items():
    ps = sorted({blk for blk, _ in parts}, key=IDX.get)
    for i, b in enumerate(ps):
        for a in ps[:i]:
            deps[b].add(a)
        # and on everything any other part imports
    allimp = set()
    for b in ps:
        allimp |= deps[b]
    for b in ps:
        deps[b] |= {d for d in allimp if d not in ps}

# order check
bad = []
for b in ORDER:
    for d in deps[b]:
        if IDX[d] >= IDX[b]:
            bad.append((b, d))
print("ORDER VIOLATIONS:", bad)

# transitive reduction for the "direct" list
def reach(b, seen=None):
    seen = set() if seen is None else seen
    for d in deps[b]:
        if d not in seen:
            seen.add(d); reach(d, seen)
    return seen
direct = {}
for b in ORDER:
    ds = deps[b]
    red = {d for d in ds if not any(d in reach(o) for o in ds if o != d)}
    direct[b] = sorted(red, key=IDX.get)

SESS = 5000  # non-test lines read per session, with the links
# one more session: link hubs, generated-code checks, crypto, weak tests
BONUS = {"B25": 1, "B03": 1, "B07": 1, "B13": 1, "B15": 1, "B20": 1, "S5": 1, "A1": 1, "A2": 1, "B14": -1}
# order dependencies that come from links, not imports
LINKDEPS = {"E1": ["A2", "K1"]}
# The state of the blocks (section 8.1 of the plan), changed by hand. What is not here is planned.
# B18 was reviewed by scheduler-review-plan.md.
STATE = {f"B{i:02d}": "reviewed" for i in range(1, 26)}

EXTRA = [
    # id, stage, name, nontest, test, generated, deps, sessions, scope
    ("K1", 9, "Client-server links (RPC, bus, identity, mTLS, secrets, metrics)", 0, 0, 0, "S8 C4", 3,
     "no own code: the links between the server track (S1-S8) and the client track (B17-B24, C1-C4)"),
    ("K2", 9, "The rebalancer across the tracks (drain ownership, data migration)", 0, 0, 0, "S8 C4", 2,
     "no own code: the rebalancer as one feature across B09, B10, B12, B15, B17-B19, B25, S3-S5, C1, C3, C4, A1, A2, L1, L3"),
    ("U1", 10, "UI: data layer and API contract (adapters, serializers, models, services, abilities, utils, mirage)",
     19885, 12559 + 11899, 0, "A2 K1", 4, "ui/app/{adapters,serializers,models,services,abilities,utils,mixins,machines}, ui/mirage, ui/tests/unit"),
    ("U2", 10, "UI: router, routes, controllers, templates, helpers, styles", 17473, 22302 + 2668 + 770, 0, "U1", 4,
     "ui/app/{router.js,app.js,routes,controllers,templates,helpers,modifiers,initializers,styles}, ui/tests/acceptance, ui/tests/pages, ui/tests/helpers"),
    ("U3", 10, "UI: workload components", 20700, 5167, 0, "U2", 4,
     "ui/app/components top-level files and {ui,jobs,job-status,allocations,clients,deployments,scaling,fs,topo-viz,evaluation-sidebar,primary-metric,services,storage,frame,job-editor,exec,servers,topology,rebalancer}, matching ui/tests/integration"),
    ("U4", 10, "UI: platform components", 18100, 5167, 0, "U2", 4,
     "ui/app/components/{packages,backups,metrics,objects,secrets,endpoints,kinds,quotas,network,admission,certificates,variable-form,access,providers}, matching ui/tests/integration"),
]
with open(sys.argv[3], "w", encoding="utf-8", newline="") as f:
    w = csv.writer(f, lineterminator="\n")
    w.writerow(["id", "stage", "name", "nontest_lines", "test_lines", "generated_lines", "test_ratio",
                "depends_on_direct", "depends_on_all", "test_only_deps", "sessions", "packages", "state"])
    tot = {"nt": 0, "t": 0, "g": 0, "s": 0}
    SESSMAP = {}
    for b in ORDER:
        s = stats[b]
        sess = -(-s["nt"] // SESS) + BONUS.get(b, 0) + (1 if s["nt"] >= 2000 and s["t"] < 0.4 * s["nt"] else 0)
        tot["nt"] += s["nt"]; tot["t"] += s["t"]; tot["g"] += s["g"]
        td = sorted(tdeps[b] - deps[b] - {b}, key=IDX.get)
        if b in LINKDEPS:
            direct[b] = direct[b] + LINKDEPS[b]
        SESSMAP[b] = sess
        w.writerow([b, META[b][1], META[b][2], s["nt"], s["t"], s["g"],
                    f'{(s["t"] / s["nt"]) if s["nt"] else 0:.2f}', " ".join(direct[b]),
                    " ".join(sorted(deps[b], key=IDX.get)), " ".join(td), sess, " ".join(sorted(s["pkgs"])),
                    STATE.get(b, "planned")])
        print(f'{b:4s} st{META[b][1]:2d} nt={s["nt"]:6d} t={s["t"]:6d} g={s["g"]:6d} sess={sess} '
              f'direct={",".join(direct[b])} testonly={",".join(td)} :: {META[b][2]}')
        tot["s"] += sess
    for e in EXTRA:
        w.writerow([e[0], e[1], e[2], e[3], e[4], e[5], f"{(e[4] / e[3]) if e[3] else 0:.2f}", e[6], e[6], "", e[7], e[8],
                    STATE.get(e[0], "planned")])
        tot["s"] += e[7]
        print(f"{e[0]:4s} st{e[1]:2d} nt={e[3]:6d} t={e[4]:6d} sess={e[7]} direct={e[6]} :: {e[2]}")
    print("TOTAL", tot)
    # critical path in sessions, unlimited reviewers
    alld = {b: set(direct[b]) for b in ORDER}
    for e in EXTRA:
        alld[e[0]] = set(e[6].split()); SESSMAP[e[0]] = e[7]
    fin = {}
    def finish(b):
        if b not in fin:
            fin[b] = SESSMAP[b] + max([finish(d) for d in alld[b]] or [0])
        return fin[b]
    end = max(alld, key=finish)
    path = [end]
    while alld[path[-1]]:
        path.append(max(alld[path[-1]], key=finish))
    print("CRITICAL PATH", finish(end), " <- ".join(path))

# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

"""Build the internal package graph of the norca directory from go list -json output.

Usage: python graph.py <scratchdir> <norca module root>
Writes pkgs.json (per package facts) and prints a summary.
"""
import json, os, re, sys
from collections import defaultdict

S = sys.argv[1]
ROOT = sys.argv[2]
PREFIX = "github.com/bacanoo-io/norca/"
ALIASES = {"github.com/hashicorp/nomad/api": "github.com/bacanoo-io/norca/norca/compat/upstreamapi"}

def stream(path):
    dec = json.JSONDecoder()
    with open(path, encoding="utf-8") as f:
        s = f.read()
    i = 0
    while True:
        while i < len(s) and s[i].isspace():
            i += 1
        if i >= len(s):
            return
        obj, i = dec.raw_decode(s, i)
        yield obj

def internal(p):
    p = ALIASES.get(p, p)
    return p if p.startswith(PREFIX) else None

files = [f for f in os.listdir(S) if f.startswith("list_") and f.endswith(".json")]
pk = {}
for fn in files:
    goos = fn[len("list_"):-5]
    for o in stream(os.path.join(S, fn)):
        ip = o["ImportPath"]
        if ip in ALIASES.values() or ip == "github.com/hashicorp/nomad/api":
            ip = "github.com/bacanoo-io/norca/norca/compat/upstreamapi"
        d = pk.setdefault(ip, {"dir": o.get("Dir"), "imports": set(), "testimports": set(),
                               "name": o.get("Name"), "module": (o.get("Module") or {}).get("Path"),
                               "cgo": False, "goos": set()})
        d["goos"].add(goos)
        if o.get("CgoFiles"):
            d["cgo"] = True
        for i in o.get("Imports") or []:
            q = internal(i)
            if q and q != ip:
                d["imports"].add(q)
        for i in (o.get("TestImports") or []) + (o.get("XTestImports") or []):
            q = internal(i)
            if q and q != ip:
                d["testimports"].add(q)
        if o.get("Error"):
            d.setdefault("errors", set()).add(o["Error"].get("Err", "")[:200])

GEN_RE = re.compile(r"^// Code generated .* DO NOT EDIT\.$", re.M)

def count(path):
    with open(path, encoding="utf-8", errors="replace") as f:
        txt = f.read()
    n = txt.count("\n") + (0 if txt.endswith("\n") or not txt else 1)
    head = txt[:4000]
    gen = bool(GEN_RE.search(head)) or os.path.basename(path).endswith(".pb.go") \
        or "bindata" in os.path.basename(path)
    gogen = "//go:generate" in txt
    m = re.search(r"^//go:build (.+)$", head, re.M)
    return n, gen, gogen, (m.group(1) if m else None)

for ip, d in pk.items():
    nt = t = g = 0
    genfiles, gogens, tags = [], [], defaultdict(int)
    nfiles = ntfiles = 0
    if d["dir"] and os.path.isdir(d["dir"]):
        for f in os.listdir(d["dir"]):
            p = os.path.join(d["dir"], f)
            if not f.endswith(".go") or not os.path.isfile(p):
                continue
            n, gen, gogen, tag = count(p)
            if f.endswith("_test.go"):
                t += n; ntfiles += 1
            else:
                nfiles += 1
                if gen:
                    g += n; genfiles.append(f)
                else:
                    nt += n
                if tag:
                    tags[tag] += n
            if gogen:
                gogens.append(f)
    d.update(nontest=nt, test=t, gen=g, genfiles=genfiles, gogen=gogens, tags=dict(tags),
             nfiles=nfiles, ntfiles=ntfiles)

# reverse edges
for ip, d in pk.items():
    d["imports"] = sorted(x for x in d["imports"] if x in pk)
    d["testimports"] = sorted(x for x in d["testimports"] if x in pk and x not in d["imports"])
rev = defaultdict(set)
for ip, d in pk.items():
    for x in d["imports"]:
        rev[x].add(ip)

# level = longest path to a leaf
level = {}
def lv(p, stack=()):
    if p in level:
        return level[p]
    if p in stack:
        raise SystemExit("cycle " + " -> ".join(stack + (p,)))
    l = 0
    for x in pk[p]["imports"]:
        l = max(l, lv(x, stack + (p,)) + 1)
    level[p] = l
    return l
sys.setrecursionlimit(10000)
for p in pk:
    lv(p)

out = {}
for ip, d in pk.items():
    out[ip] = {k: (sorted(v) if isinstance(v, set) else v) for k, v in d.items()}
    out[ip]["importedby"] = sorted(rev[ip])
    out[ip]["level"] = level[ip]
    out[ip]["short"] = ip[len(PREFIX):]
with open(os.path.join(S, "pkgs.json"), "w", encoding="utf-8", newline="") as f:
    json.dump(out, f, indent=1)

tot_nt = sum(d["nontest"] for d in out.values())
tot_t = sum(d["test"] for d in out.values())
tot_g = sum(d["gen"] for d in out.values())
print("packages", len(out), "nontest", tot_nt, "test", tot_t, "generated", tot_g)
print("max level", max(level.values()))

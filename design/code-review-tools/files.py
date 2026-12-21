# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

"""List the files of a package directory: non-test lines, matching test lines.

Usage: python files.py <dir> [minlines]
Prints: lines  testlines(of <base>_test.go and <base>_*_test.go)  file
"""
import os, sys
d = sys.argv[1]
mn = int(sys.argv[2]) if len(sys.argv) > 2 else 0
def n(p):
    with open(p, encoding="utf-8", errors="replace") as f:
        return f.read().count("\n")
fs = sorted(f for f in os.listdir(d) if f.endswith(".go"))
tests = {f: n(os.path.join(d, f)) for f in fs if f.endswith("_test.go")}
used = set()
tot = 0
for f in fs:
    if f.endswith("_test.go"):
        continue
    base = f[:-3]
    t = 0
    for tf, tl in tests.items():
        if tf == base + "_test.go" or tf.startswith(base + "_") and tf.endswith("_test.go"):
            if tf not in used:
                t += tl; used.add(tf)
    l = n(os.path.join(d, f))
    tot += l
    if l >= mn:
        print(f"{l:6d} {t:6d} {f}")
rest = sum(v for k, v in tests.items() if k not in used)
print(f"total {tot}, tests unmatched {rest}")

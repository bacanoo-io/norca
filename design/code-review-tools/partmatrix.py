# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

"""Part-to-part reference matrix of a split package, from xref output.

Usage: python partmatrix.py <pkg rel path> <xref file>
Uses the SPLIT rules of blocks.py.
"""
import fnmatch, os, re, sys
from collections import defaultdict

src = open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "blocks.py"), encoding="utf-8").read()
m = re.search(r"^SPLIT = (\{.*?^\})", src, re.S | re.M)
SPLIT = eval(m.group(1))
pkg, xf = sys.argv[1], sys.argv[2]
rules = SPLIT[pkg]
def part(f):
    for b, pats in rules:
        if any(fnmatch.fnmatch(f, p) for p in pats):
            return b
cnt = defaultdict(int)
for line in open(xf, encoding="utf-8"):
    u, o, n = line.split()
    if "generated" in u:
        continue
    pu, po = part(u), part(o)
    if pu != po:
        cnt[(pu, po)] += int(n)
parts = [b for b, _ in rules]
order = sorted(parts)
print("user\\owner " + " ".join(f"{p:>6s}" for p in order))
for u in order:
    print(f"{u:10s} " + " ".join(f"{cnt[(u, o)]:6d}" for o in order))

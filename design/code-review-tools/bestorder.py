# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

"""Order the parts of a split package so that the fewest references point
forward. Usage: python bestorder.py <pkg rel path> <xref file>
"""
import itertools, os, sys, subprocess
from collections import defaultdict
pkg, xf = sys.argv[1], sys.argv[2]
out = subprocess.run([sys.executable, "-I", os.path.join(os.path.dirname(os.path.abspath(__file__)), "partmatrix.py"), pkg, xf], capture_output=True, text=True).stdout.splitlines()
hdr = out[0].split()[1:]
cnt = {}
for l in out[1:]:
    f = l.split(); u = f[0]
    for o, n in zip(hdr, f[1:]): cnt[(u, o)] = int(n)
tot = sum(cnt.values())
best = []
for perm in itertools.permutations(hdr):
    pos = {p: i for i, p in enumerate(perm)}
    back = sum(n for (u, o), n in cnt.items() if pos[o] > pos[u])
    best.append((back, perm))
best.sort()
for b, p in best[:5]: print(b, tot, " ".join(p))

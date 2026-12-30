#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0
"""Asks cloud-init what it takes of userdata.json, and compares.

The Go test TestCheckUserData_Table compares the same table with CheckUserData. So
when both pass, Norca refuses what cloud-init would leave out, and nothing else but
the known differences. It needs the packages cloud-init and python3-yaml.

A row has "accepted", the answer of CheckUserData, and "cloud_init" when the one of
cloud-init is known to be another, with the reason in "why". The exit code is 1 if
cloud-init gives another answer than the table says.
"""

import json
import logging
import os
import sys

import yaml
from cloudinit import handlers, safeyaml, util, version

# The function that cloud-init reads its settings with. It has other classes than
# PyYAML alone, and not every version has it under this name.
LOAD = getattr(safeyaml, "load", None) or yaml.safe_load


def ask(data):
    """Returns if cloud-init takes the user data, and why not."""
    kind = handlers.type_from_starts_with(data)
    if kind is None:
        return not data.strip(), "unknown first line"
    want = {"text/cloud-config": dict, "text/cloud-config-archive": (list, set)}.get(kind)
    if want is None:
        return True, ""  # cloud-init does not read it as YAML
    try:
        value = LOAD(data)
    except Exception as err:  # each one ends in user data that is left out
        text = getattr(err, "problem", None) or str(err)
        return False, "%s: %s" % (type(err).__name__, text)
    if value is None:
        return True, ""  # there is nothing to leave out
    if not isinstance(value, want):
        return False, "it is a %s" % type(value).__name__
    return True, ""


def ask_util(data):
    """The same by the function that cloud-init calls, which has no reasons."""
    kind = handlers.type_from_starts_with(data)
    allowed = {"text/cloud-config": (dict,), "text/cloud-config-archive": (list, set)}.get(kind)
    if allowed is None or not hasattr(util, "load_yaml"):
        return None
    nothing = object()
    try:
        return util.load_yaml(data, default=nothing, allowed=allowed) is not nothing
    except Exception:
        return False


def main():
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "userdata.json")
    with open(path, encoding="utf-8") as f:
        table = json.load(f)
    logging.disable(logging.CRITICAL)  # util.load_yaml warns about each refusal
    print("cloud-init %s, PyYAML %s, loader %s" % (version.version_string(), yaml.__version__, LOAD.__module__))
    wrong = 0
    for row in table:
        got, why = ask(row["data"])
        want = row.get("cloud_init", row["accepted"])
        mark = "same"
        if got != want:
            mark = "WRONG"
            wrong += 1
        elif got != row["accepted"]:
            mark = "known"
        print("%-5s cloud-init=%-7s norca=%-7s %-40s %s" % (
            mark, "takes" if got else "refuses", "takes" if row["accepted"] else "refuses", row["name"], why))
        # Nothing at all is no value for util.load_yaml, and no fault.
        by_util = ask_util(row["data"])
        if by_util is False and got and LOAD(row["data"]) is not None:
            print("WRONG util.load_yaml refuses it, and the loader takes it")
            wrong += 1
        if by_util is True and not got:
            print("WRONG util.load_yaml takes it, and the loader refuses it")
            wrong += 1
    print("%d rows, %d wrong" % (len(table), wrong))
    return 1 if wrong else 0


if __name__ == "__main__":
    sys.exit(main())

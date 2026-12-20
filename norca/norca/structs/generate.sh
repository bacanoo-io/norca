#!/usr/bin/env bash
# Copyright (c) HashiCorp, Inc.
# SPDX-License-Identifier: MPL-2.0
# SPDX-FileCopyrightText: 2026 Norca contributors

set -e

# The order of the input files decides the order of the generated code: sort
# them by byte value whatever the locale, as CI does.
export LC_ALL=C

# scripts/codecgen.sh runs codecgen with the patched copy of go-msgpack that
# Go 1.25+ needs and the options the generated codecs of the module share.
SCRIPTS="$(cd "$(dirname "$0")/../../scripts" && pwd)"

FILES="$(ls ./*.go | grep -v -e _test.go -e .generated.go | tr '\n' ' ')"
bash "${SCRIPTS}/codecgen.sh" structs.generated.go \
    -d 100 \
    -nr="(^ACLCache$)|(^IdentityClaims$)" \
    ${FILES}
